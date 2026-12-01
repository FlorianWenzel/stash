package main

// Naming what is in a photo through OpenRouter, which passes the question
// on to a model of one's choice (by default the same Claude as directly).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	defaultOpenRouterModel = "anthropic/claude-opus-5.5"
	defaultOpenRouterBase  = "https://openrouter.ai/api/v1"
)

// openRouterRecognizer asks a model over OpenRouter's chat completions.
type openRouterRecognizer struct {
	key    string
	model  string
	base   string // "https://openrouter.ai/api/v1", or a test's stand-in
	client *http.Client
	// How long to wait before the first retry; the second waits twice that.
	pause time.Duration
}

func newOpenRouterRecognizer(key, model, base string) *openRouterRecognizer {
	if model == "" {
		model = defaultOpenRouterModel
	}
	if base == "" {
		base = defaultOpenRouterBase
	}
	return &openRouterRecognizer{
		key: key, model: model, base: strings.TrimRight(base, "/"),
		client: &http.Client{Timeout: apiPatience},
		pause:  time.Second,
	}
}

func (o *openRouterRecognizer) Recognize(ctx context.Context, jpeg []byte, _ int) (Recognition, error) {
	request, err := json.Marshal(map[string]any{
		"model":      o.model,
		"max_tokens": maxTokens,
		// Somebody is standing at the tray: a quick look, not a study.
		"reasoning": map[string]any{"effort": effort},
		"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": "item", "strict": true, "schema": recognitionSchema,
		}},
		"messages": []any{map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{
					"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpeg),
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
		text, err = o.ask(ctx, request)
		if err == nil || !errors.Is(err, errRetry) || attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return Recognition{}, ctx.Err()
		case <-time.After(o.pause << attempt):
		}
	}
	if err != nil {
		return Recognition{}, err
	}
	return parseRecognition(text)
}

// ask sends the request once and gives the text of the answer.
func (o *openRouterRecognizer) ask(ctx context.Context, body []byte) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, o.base+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+o.key)
	request.Header.Set("X-Title", "stash")
	response, err := o.client.Do(request)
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
	// OpenRouter reports some failures of the model behind it with status
	// 200 and an "error" in the body.
	var answer struct {
		Error *struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
				Refusal string `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
	}
	parseErr := json.Unmarshal(data, &answer)
	if response.StatusCode != http.StatusOK || (parseErr == nil && answer.Error != nil) {
		message := ""
		if answer.Error != nil {
			message = answer.Error.Message
		}
		err := fmt.Errorf("OpenRouter answered %d: %s", response.StatusCode, clip(message, 300))
		if response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500 {
			return "", fmt.Errorf("%w: %v", errRetry, err)
		}
		return "", err
	}
	if parseErr != nil {
		return "", fmt.Errorf("OpenRouter's answer is not JSON: %v", parseErr)
	}
	if len(answer.Choices) == 0 {
		return "", errors.New("OpenRouter's answer has no choices")
	}
	choice := answer.Choices[0]
	// A declined or cut-off answer is not the JSON we asked for.
	if choice.FinishReason == "length" || choice.FinishReason == "content_filter" || choice.Message.Refusal != "" {
		return "", fmt.Errorf("the model stopped with %q", choice.FinishReason)
	}
	if strings.TrimSpace(choice.Message.Content) == "" {
		return "", errors.New("the model's answer has no text")
	}
	return choice.Message.Content, nil
}
