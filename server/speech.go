package main

// Asking by voice. The knob records what is said while a finger rests on
// its glass and sends the sound; a model that takes sound says what it
// heard and what to search for, and the knob is told what was found.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
)

const (
	defaultSpeechModel = "google/gemini-4-hydrogen"
	// The knob's recording: 16 000 samples a second, 16 bits each, one channel.
	speechRate = 16000
	// Longer than this is not listened to: ten seconds.
	maxSpeechBytes = 10 * speechRate * 2
	// Shorter than this is a finger that slipped: a third of a second.
	minSpeechBytes = speechRate * 2 / 3
	// A knob's display has room for this many answers to turn through.
	maxFound = 5
)

const speechPrompt = `This is a short voice recording of someone asking where an item is in their storage boxes at home (electronics parts, tools, hardware, cables, household things). They speak German or English.

Answer with one JSON object and nothing else:

- "heard": what was said, word for word, in the language spoken. Empty if nothing can be understood.
- "queries": 1 to 4 short search phrases for the item itself, without words like "where is" or "my": its name as spoken, the same in the other of German and English, and a common other name for it if there is one. Empty if nothing can be understood.`

var speechSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"heard":   map[string]any{"type": "string"},
		"queries": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	},
	"required":             []string{"heard", "queries"},
	"additionalProperties": false,
}

// Listener makes of a recording what was said and what to search for.
type Listener interface {
	Hear(ctx context.Context, wav []byte) (heard string, queries []string, err error)
}

// openRouterListener asks a model that takes sound, over OpenRouter.
type openRouterListener struct{ api *openRouterRecognizer }

func newOpenRouterListener(key, model, base string) openRouterListener {
	if model == "" {
		model = defaultSpeechModel
	}
	return openRouterListener{api: newOpenRouterRecognizer(key, model, base)}
}

func (l openRouterListener) Hear(ctx context.Context, wav []byte) (string, []string, error) {
	request, err := json.Marshal(map[string]any{
		"model":      l.api.model,
		"max_tokens": 2000,
		"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": "question", "strict": true, "schema": speechSchema,
		}},
		"messages": []any{map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_audio", "input_audio": map[string]any{
					"data": base64.StdEncoding.EncodeToString(wav), "format": "wav",
				}},
				map[string]any{"type": "text", "text": speechPrompt},
			},
		}},
	})
	if err != nil {
		return "", nil, err
	}
	text, err := l.api.ask(ctx, request)
	if err != nil {
		return "", nil, err
	}
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end < start {
		return "", nil, errors.New("the answer holds no JSON object")
	}
	var answer struct {
		Heard   string   `json:"heard"`
		Queries []string `json:"queries"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &answer); err != nil {
		return "", nil, err
	}
	queries := []string{}
	for _, query := range answer.Queries {
		if query = oneLine(query); query != "" && len(queries) < 4 {
			queries = append(queries, clip(query, 60))
		}
	}
	return clip(oneLine(answer.Heard), 80), queries, nil
}

// speechWAV makes a WAV file of the knob's samples. The microphone's
// samples sit on a constant offset and are quiet; both are put right, so
// that the model gets speech at a usual level.
func speechWAV(pcm []byte) []byte {
	samples := make([]int32, len(pcm)/2)
	var sum int64
	for i := range samples {
		samples[i] = int32(int16(binary.LittleEndian.Uint16(pcm[i*2:])))
		sum += int64(samples[i])
	}
	if len(samples) == 0 {
		return nil
	}
	offset := int32(sum / int64(len(samples)))
	var loudest int32 = 1
	for i := range samples {
		samples[i] -= offset
		loudest = max(loudest, max(samples[i], -samples[i]))
	}
	// Up to nine tenths of full scale, but never more than twentyfold: a
	// recording of silence should stay nearly silent.
	gain := min(float64(29000)/float64(loudest), 20)
	size := uint32(len(samples) * 2)
	wav := bytes.NewBuffer(make([]byte, 0, 44+size))
	put := func(values ...any) {
		for _, value := range values {
			_ = binary.Write(wav, binary.LittleEndian, value)
		}
	}
	wav.WriteString("RIFF")
	put(36 + size)
	wav.WriteString("WAVEfmt ")
	// 16 bytes of format: plain samples, one channel, the rate, bytes a
	// second, bytes a sample, bits a sample.
	put(uint32(16), uint16(1), uint16(1), uint32(speechRate), uint32(speechRate*2), uint16(2), uint16(16))
	wav.WriteString("data")
	put(size)
	for _, sample := range samples {
		put(int16(max(-32768, min(32767, float64(sample)*gain))))
	}
	return wav.Bytes()
}

// found is what a knob is told after a question: what was heard and up to
// five items, best first. Or why there is nothing.
func (s *server) answerSpeech(ctx context.Context, pcm []byte) map[string]any {
	nothing := func(heard, reason string) map[string]any {
		return map[string]any{"type": "found", "heard": heard, "items": []any{}, "error": reason}
	}
	if s.listener == nil {
		return nothing("", "no speech model")
	}
	if len(pcm) < minSpeechBytes {
		return nothing("", "too short")
	}
	heard, queries, err := s.listener.Hear(ctx, speechWAV(pcm))
	if err != nil {
		s.logf("listening to a question: %v", err)
		return nothing("", "not understood")
	}
	if len(queries) == 0 {
		return nothing(heard, "not understood")
	}
	boxes, _, _ := s.store.Boxes(ctx)
	names := map[int]string{}
	for _, box := range boxes {
		names[box.ID] = box.Name
	}
	items, seen := []any{}, map[int]bool{}
	for _, query := range queries {
		matches, err := s.store.Search(ctx, query, maxFound)
		if err != nil {
			s.logf("searching for %q: %v", query, err)
			continue
		}
		for _, item := range matches {
			if !seen[item.ID] && len(items) < maxFound {
				seen[item.ID] = true
				items = append(items, map[string]any{
					"id": item.ID, "short_name": item.ShortName, "detail": item.Detail, "box": item.Box, "box_name": names[item.Box],
				})
			}
		}
	}
	s.logf("asked by voice: %q, searched %q, found %d", heard, queries, len(items))
	if len(items) == 0 {
		return nothing(heard, "nothing found")
	}
	return map[string]any{"type": "found", "heard": heard, "items": items}
}
