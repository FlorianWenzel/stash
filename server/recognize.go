package main

// Naming what is in a photo. Either Claude looks at it, or, without an API
// key, a stand-in gives every item a number so that the rest can be tried.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Recognition is what a recognizer says about one photo.
type Recognition struct {
	ShortName    string        `json:"short_name"`
	Detail       string        `json:"detail"`
	Description  string        `json:"description"`
	Tags         []string      `json:"tags"`
	Alternatives []Alternative `json:"alternatives"`
}

type Recognizer interface {
	// Recognize names the item in a JPEG. `number` is the number the item
	// will be stored under.
	Recognize(ctx context.Context, jpeg []byte, number int) (Recognition, error)
}

// stubRecognizer is the stand-in.
type stubRecognizer struct{}

func (stubRecognizer) Recognize(_ context.Context, _ []byte, number int) (Recognition, error) {
	return Recognition{
		ShortName:   "Item " + strconv.Itoa(number),
		Description: "Not recognised yet (no vision model configured)",
		Tags:        []string{},
	}, nil
}

const (
	defaultModel   = "claude-opus-5-5"
	defaultAPIBase = "https://api.anthropic.com"
	// The version of the Messages API this request is written for.
	apiVersion = "2026-10-21"
	// Lets the API hand a request that one model declines to another one
	// by itself, instead of the capture failing.
	fallbackBeta = "server-side-fallback-2026-07-01"
	// The model thinks before it answers and that counts too, so this is
	// far more than the answer needs.
	maxTokens = 16000
	// Somebody is standing at the tray, waiting: a quick look, not a study.
	effort = "low"
	// One try may take this long; with the retries, see Recognize.
	apiPatience = 40 * time.Second
)

const recognitionPrompt = `This photo shows one item (or a handful of the same item) lying on a tray, about to be put away in a storage box at home. Most are electronics parts, tools, hardware, cables and household things. Name it so that its owner finds it again months later by searching.

Answer with one JSON object and nothing else:

- "short_name": what it is, at most 20 characters, for a very small display. Specific beats generic: "USB-C Breakout", not "Circuit board". Read printed labels and part numbers if there are any.
- "detail": at most 20 characters with what tells it apart from similar things: the quantity if there are several ("4x"), a key value or size ("10 kΩ", "M3 x 12", "5 V · 2 A"). Empty if there is nothing to say.
- "description": one or two sentences on what it is and what it is for, with what is visible (colour, markings, connectors, condition).
- "tags": 8 to 20 lower-case search words, in English AND in German: the thing itself, synonyms and everyday names, its category, what it is used for or with, and what somebody who has forgotten its proper name might type (for heat shrink tubing: "heat shrink", "shrink tube", "schrumpfschlauch", "isolierung", "insulation", "kabel", "cable").
- "alternatives": if you are not sure what it is, up to 2 other plausible readings, each an object with "short_name" and "detail" under the same limits. An empty list if you are sure.`

// The shape the answer must have. Lengths cannot be demanded here; they
// are in the prompt and enforced in tidy.
var recognitionSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"short_name":  map[string]any{"type": "string"},
		"detail":      map[string]any{"type": "string"},
		"description": map[string]any{"type": "string"},
		"tags":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"alternatives": map[string]any{"type": "array", "items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"short_name": map[string]any{"type": "string"},
				"detail":     map[string]any{"type": "string"},
			},
			"required":             []string{"short_name", "detail"},
			"additionalProperties": false,
		}},
	},
	"required":             []string{"short_name", "detail", "description", "tags", "alternatives"},
	"additionalProperties": false,
}

// claudeRecognizer asks Claude over the Messages API.
type claudeRecognizer struct {
	key    string
	model  string
	base   string // "https://api.anthropic.com", or a test's stand-in
	client *http.Client
	// How long to wait before the first retry; the second waits twice that.
	pause time.Duration
}

func newClaudeRecognizer(key, model, base string) *claudeRecognizer {
	if model == "" {
		model = defaultModel
	}
	if base == "" {
		base = defaultAPIBase
	}
	return &claudeRecognizer{
		key: key, model: model, base: strings.TrimRight(base, "/"),
		client: &http.Client{Timeout: apiPatience},
		pause:  time.Second,
	}
}

// errRetry marks a failure that may not happen again: too many requests,
// or trouble on the API's side.
var errRetry = errors.New("worth another try")

func (c *claudeRecognizer) Recognize(ctx context.Context, jpeg []byte, _ int) (Recognition, error) {
	request, err := json.Marshal(map[string]any{
		"model":      c.model,
		"max_tokens": maxTokens,
		"fallbacks":  "default",
		"output_config": map[string]any{
			"effort": effort,
			"format": map[string]any{"type": "json_schema", "schema": recognitionSchema},
		},
		"messages": []any{map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "image", "source": map[string]any{
					"type": "base64", "media_type": "image/jpeg", "data": base64.StdEncoding.EncodeToString(jpeg),
				}},
				map[string]any{"type": "text", "text": recognitionPrompt},
			},
		}},
	})
	if err != nil {
		return Recognition{}, err
	}
	var text string
	for attempt := 0; ; attempt++ {
		text, err = c.ask(ctx, request)
		if err == nil || !errors.Is(err, errRetry) || attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return Recognition{}, ctx.Err()
		case <-time.After(c.pause << attempt):
		}
	}
	if err != nil {
		return Recognition{}, err
	}
	return parseRecognition(text)
}

// ask sends the request once and gives the text of the answer.
func (c *claudeRecognizer) ask(ctx context.Context, body []byte) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", c.key)
	request.Header.Set("anthropic-version", apiVersion)
	request.Header.Set("anthropic-beta", fallbackBeta)
	response, err := c.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: %v", errRetry, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("%w: %v", errRetry, err)
	}
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &failure)
		err := fmt.Errorf("the API answered %d %s: %s", response.StatusCode, failure.Error.Type, clip(failure.Error.Message, 300))
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
			return "", fmt.Errorf("%w: %v", errRetry, err)
		}
		return "", err
	}
	var message struct {
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(data, &message); err != nil {
		return "", fmt.Errorf("the API's answer is not JSON: %v", err)
	}
	// A declined or cut-off answer is not the JSON we asked for, whatever
	// text may be in it.
	if message.StopReason == "refusal" || message.StopReason == "max_tokens" {
		return "", fmt.Errorf("the model stopped with %q", message.StopReason)
	}
	// Before the text there may be blocks of other kinds (thinking).
	var text strings.Builder
	for _, block := range message.Content {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	if text.Len() == 0 {
		return "", errors.New("the model's answer has no text")
	}
	return text.String(), nil
}

// parseRecognition reads the model's answer. The API is asked to return
// exactly the JSON object, but nothing here relies on that: code fences
// and words around the object are skipped and everything is cut to size.
func parseRecognition(text string) (Recognition, error) {
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end < start {
		return Recognition{}, errors.New("the answer holds no JSON object")
	}
	var recognition Recognition
	if err := json.Unmarshal([]byte(text[start:end+1]), &recognition); err != nil {
		return Recognition{}, fmt.Errorf("the answer is not the JSON asked for: %v", err)
	}
	recognition = tidy(recognition)
	if recognition.ShortName == "" {
		return Recognition{}, errors.New("the answer names nothing")
	}
	return recognition, nil
}

// oneLine removes line breaks and doubled spaces.
func oneLine(text string) string { return strings.Join(strings.Fields(text), " ") }

// tidy brings a recognition within the limits of display and database.
func tidy(r Recognition) Recognition {
	r.ShortName = strings.TrimSpace(clip(oneLine(r.ShortName), maxShortName))
	r.Detail = strings.TrimSpace(clip(oneLine(r.Detail), maxDetail))
	r.Description = strings.TrimSpace(clip(oneLine(r.Description), maxDescription))
	r.Tags = tidyTags(r.Tags)
	alternatives := []Alternative{}
	for _, a := range r.Alternatives {
		a.ShortName = strings.TrimSpace(clip(oneLine(a.ShortName), maxShortName))
		a.Detail = strings.TrimSpace(clip(oneLine(a.Detail), maxDetail))
		if a.ShortName != "" && len(alternatives) < maxAlternates {
			alternatives = append(alternatives, a)
		}
	}
	r.Alternatives = alternatives
	return r
}

// tidyTags makes tags lower case, drops empty and repeated ones and keeps
// their number and length in bounds.
func tidyTags(tags []string) []string {
	tidied := []string{}
	for _, tag := range tags {
		tag = strings.TrimSpace(clip(strings.ToLower(oneLine(tag)), maxTagLength))
		if tag != "" && !slices.Contains(tidied, tag) && len(tidied) < maxTags {
			tidied = append(tidied, tag)
		}
	}
	return tidied
}
