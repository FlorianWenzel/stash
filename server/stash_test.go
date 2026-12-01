package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// ---- words ----

func TestSearchTerms(t *testing.T) {
	cases := map[string][]string{
		"":                           {},
		"  ?!  ":                     {},
		"Heat-Shrink tubes":          {"heat", "shrink", "tubes"},
		"Schrumpfschlauch, 3mm":      {"schrumpfschlauch", "3mm"},
		"USB usb Usb":                {"usb"},
		"Größe M3":                   {"größe", "m3"},
		"a b c d e f g h i j":        {"a", "b", "c", "d", "e", "f", "g", "h"},
		"it's 'quoted' & (bracketed": {"it", "s", "quoted", "bracketed"},
	}
	for query, want := range cases {
		if got := searchTerms(query); !reflect.DeepEqual(got, want) {
			t.Errorf("searchTerms(%q) = %q, want %q", query, got, want)
		}
	}
	if long := searchTerms(strings.Repeat("ä", 100)); utf8.RuneCountInString(long[0]) != maxTermLength {
		t.Errorf("a long word is not cut to %d characters: %d", maxTermLength, utf8.RuneCountInString(long[0]))
	}
}

func TestPrefixQuery(t *testing.T) {
	if got := prefixQuery([]string{"heat", "shrink"}); got != "'heat':* | 'shrink':*" {
		t.Errorf("got %s", got)
	}
	// One letter must not match every word that begins with it.
	if got := prefixQuery([]string{"usb", "c"}); got != "'usb':* | 'c'" {
		t.Errorf("got %s", got)
	}
}

func TestClipKeepsCharactersWhole(t *testing.T) {
	if got := clip("Größenänderung", 4); got != "Größ" {
		t.Errorf("got %q", got)
	}
	if got := clip("kΩ", 5); got != "kΩ" {
		t.Errorf("got %q", got)
	}
}

// ---- naming ----

func TestStubNamesByNumber(t *testing.T) {
	got, err := stubRecognizer{}.Recognize(context.Background(), testJPEG, 41)
	want := Recognition{ShortName: "Item 41", Description: "Not recognised yet (no vision model configured)", Tags: []string{}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestParseRecognition(t *testing.T) {
	text := "Here you go:\n```json\n" + `{
		"short_name": "  Schrumpfschlauch-Sortiment groß ",
		"detail": "120 Stück · 2–10 mm Ø farbig",
		"description": "An assortment of heat shrink\ntubing in a plastic case.",
		"tags": ["Heat Shrink", "schrumpfschlauch", "heat shrink", " ", "Isolierung"],
		"alternatives": [
			{"short_name": "Kabelbinder", "detail": "100x"},
			{"short_name": "", "detail": "nameless"},
			{"short_name": "Aderendhülsen-Sortiment XXL", "detail": ""},
			{"short_name": "Third", "detail": ""}
		]
	}` + "\n```\nAnything else?"
	got, err := parseRecognition(text)
	if err != nil {
		t.Fatal(err)
	}
	want := Recognition{
		ShortName:   "Schrumpfschlauch-Sor",
		Detail:      "120 Stück · 2–10 mm",
		Description: "An assortment of heat shrink tubing in a plastic case.",
		Tags:        []string{"heat shrink", "schrumpfschlauch", "isolierung"},
		Alternatives: []Alternative{
			{ShortName: "Kabelbinder", Detail: "100x"},
			{ShortName: "Aderendhülsen-Sortim", Detail: ""},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	for _, field := range []string{got.ShortName, got.Detail, got.Alternatives[1].ShortName} {
		if !utf8.ValidString(field) || utf8.RuneCountInString(field) > 20 {
			t.Errorf("%q is not a whole text of at most 20 characters", field)
		}
	}

	// Without the optional parts.
	got, err = parseRecognition(`{"short_name":"Relay","detail":"","description":"","tags":null}`)
	if err != nil || got.ShortName != "Relay" || got.Tags == nil || got.Alternatives == nil || len(got.Tags)+len(got.Alternatives) != 0 {
		t.Errorf("got %+v, %v", got, err)
	}

	for _, bad := range []string{"", "I cannot see anything.", "{", `{"short_name": 12}`, `{"short_name":"  ","detail":"x"}`, `["short_name"]`} {
		if got, err := parseRecognition(bad); err == nil {
			t.Errorf("parseRecognition(%q) gave %+v, want an error", bad, got)
		}
	}
}

// claudeAPI imitates the Messages API as far as the recognizer uses it.
func claudeAPI(t *testing.T, answer func(call int, w http.ResponseWriter)) (*claudeRecognizer, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := int(calls.Add(1))
		if r.Method != "POST" || r.URL.Path != "/v1/messages" {
			t.Errorf("asked %s %s", r.Method, r.URL.Path)
		}
		for name, want := range map[string]string{
			"x-api-key": "sk-test", "anthropic-version": "2026-10-21", "content-type": "application/json",
			"anthropic-beta": "server-side-fallback-2026-07-01",
		} {
			if got := r.Header.Get(name); got != want {
				t.Errorf("header %s: %q, want %q", name, got, want)
			}
		}
		var request struct {
			Model        string `json:"model"`
			MaxTokens    int    `json:"max_tokens"`
			Temperature  *int   `json:"temperature"`
			Fallbacks    string `json:"fallbacks"`
			Thinking     any    `json:"thinking"`
			OutputConfig struct {
				Effort string `json:"effort"`
				Format struct {
					Type   string         `json:"type"`
					Schema map[string]any `json:"schema"`
				} `json:"format"`
			} `json:"output_config"`
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type   string `json:"type"`
					Text   string `json:"text"`
					Source struct {
						Type      string `json:"type"`
						MediaType string `json:"media_type"`
						Data      string `json:"data"`
					} `json:"source"`
				} `json:"content"`
			} `json:"messages"`
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("the request is not JSON: %v", err)
		}
		if request.Model != "claude-test-model" || request.MaxTokens < 1024 || request.Fallbacks != "default" {
			t.Errorf("model %q, max_tokens %d, fallbacks %q", request.Model, request.MaxTokens, request.Fallbacks)
		}
		// Neither is accepted by current models at this API version.
		if request.Temperature != nil || request.Thinking != nil {
			t.Error("the request sets temperature or thinking")
		}
		if f := request.OutputConfig.Format; f.Type != "json_schema" || f.Schema["additionalProperties"] != false || request.OutputConfig.Effort == "" {
			t.Errorf("output_config is %+v", request.OutputConfig)
		}
		if len(request.Messages) != 1 || request.Messages[0].Role != "user" || len(request.Messages[0].Content) != 2 {
			t.Fatalf("messages are %+v", request.Messages)
		}
		image, words := request.Messages[0].Content[0], request.Messages[0].Content[1]
		photo, _ := base64.StdEncoding.DecodeString(image.Source.Data)
		if image.Type != "image" || image.Source.Type != "base64" || image.Source.MediaType != "image/jpeg" || string(photo) != string(testJPEG) {
			t.Errorf("the image block is wrong: %s %s %s", image.Type, image.Source.Type, image.Source.MediaType)
		}
		if words.Type != "text" || !strings.Contains(words.Text, "short_name") || !strings.Contains(words.Text, "German") {
			t.Errorf("the prompt is missing or thin: %q", words.Text)
		}
		answer(call, w)
	}))
	t.Cleanup(api.Close)
	recognizer := newClaudeRecognizer("sk-test", "claude-test-model", api.URL+"/")
	recognizer.pause = time.Millisecond
	return recognizer, &calls
}

// message writes an answer of the API with the given text.
func message(w http.ResponseWriter, stopReason, text string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id": "msg_test", "type": "message", "role": "assistant", "model": "claude-test-model", "stop_reason": stopReason,
		"content": []any{
			map[string]any{"type": "thinking", "thinking": "", "signature": "x"},
			map[string]any{"type": "text", "text": text},
		},
		"usage": map[string]any{"input_tokens": 1200, "output_tokens": 90},
	})
}

const relayAnswer = `{"short_name":"Relay Module","detail":"2x · 5 V","description":"Two-channel relay boards.","tags":["relay","relais","schalter"],"alternatives":[]}`

func TestClaudeRecognizer(t *testing.T) {
	recognizer, calls := claudeAPI(t, func(_ int, w http.ResponseWriter) { message(w, "end_turn", relayAnswer) })
	got, err := recognizer.Recognize(context.Background(), testJPEG, 1)
	if err != nil {
		t.Fatal(err)
	}
	want := Recognition{ShortName: "Relay Module", Detail: "2x · 5 V", Description: "Two-channel relay boards.", Tags: []string{"relay", "relais", "schalter"}, Alternatives: []Alternative{}}
	if !reflect.DeepEqual(got, want) || calls.Load() != 1 {
		t.Errorf("got %+v after %d calls", got, calls.Load())
	}
}

func TestClaudeRecognizerDefaults(t *testing.T) {
	recognizer := newClaudeRecognizer("sk-test", "", "")
	if recognizer.model != "claude-opus-5-5" || recognizer.base != "https://api.anthropic.com" {
		t.Errorf("defaults are %s at %s", recognizer.model, recognizer.base)
	}
}

func TestClaudeRecognizerTriesAgainWhenTheAPIIsBusy(t *testing.T) {
	recognizer, calls := claudeAPI(t, func(call int, w http.ResponseWriter) {
		if call < 3 {
			writeJSON(w, 529, map[string]any{"type": "error", "error": map[string]any{"type": "overloaded_error", "message": "Overloaded"}})
			return
		}
		message(w, "end_turn", relayAnswer)
	})
	got, err := recognizer.Recognize(context.Background(), testJPEG, 1)
	if err != nil || got.ShortName != "Relay Module" || calls.Load() != 3 {
		t.Errorf("got %+v, %v after %d calls", got, err, calls.Load())
	}
}

func TestClaudeRecognizerFailures(t *testing.T) {
	cases := map[string]struct {
		answer func(int, http.ResponseWriter)
		calls  int32
	}{
		"a request the API rejects is not repeated": {func(_ int, w http.ResponseWriter) {
			writeJSON(w, 400, map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": "bad"}})
		}, 1},
		"a busy API is given up on after three tries": {func(_ int, w http.ResponseWriter) {
			writeJSON(w, 500, map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": "oops"}})
		}, 3},
		"a refusal":             {func(_ int, w http.ResponseWriter) { message(w, "refusal", "") }, 1},
		"an answer cut off":     {func(_ int, w http.ResponseWriter) { message(w, "max_tokens", `{"short_name":"Rel`) }, 1},
		"an answer without it":  {func(_ int, w http.ResponseWriter) { message(w, "end_turn", "I see a tray.") }, 1},
		"an answer of no shape": {func(_ int, w http.ResponseWriter) { _, _ = w.Write([]byte("<html>")) }, 1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			recognizer, calls := claudeAPI(t, c.answer)
			if got, err := recognizer.Recognize(context.Background(), testJPEG, 1); err == nil {
				t.Errorf("got %+v, want an error", got)
			}
			if calls.Load() != c.calls {
				t.Errorf("%d calls, want %d", calls.Load(), c.calls)
			}
		})
	}
}

// ---- captures ----

func TestCaptureFromTapToAccept(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	knob := s.knob()
	if boxes := knob.nextOf("boxes"); len(boxes["boxes"].([]any)) != 0 || len(boxes["recent"].([]any)) != 0 {
		t.Errorf("first boxes: %v", boxes)
	}
	if camera := knob.nextOf("camera"); camera["online"] != false {
		t.Errorf("camera before one connected: %v", camera)
	}
	camera := s.camera()
	if online := knob.nextOf("camera"); online["online"] != true {
		t.Errorf("camera after one connected: %v", online)
	}

	knob.say(`{"type":"capture","box":12}`)
	if boxes := knob.nextOf("boxes"); !reflect.DeepEqual(boxes["boxes"], []any{map[string]any{"id": 12.0, "name": "", "count": 0.0}}) {
		t.Errorf("boxes after the tap: %v", boxes)
	}
	waiting := knob.capture("waiting")
	id, _ := waiting["id"].(string)
	if len(id) != 6 || waiting["box"] != 12.0 || len(waiting) != 4 {
		t.Errorf("waiting: %v", waiting)
	}
	if shoot := camera.nextOf("capture"); shoot["id"] != id || len(shoot) != 2 {
		t.Errorf("to the camera: %v", shoot)
	}
	if status := s.upload(id); status != http.StatusAccepted {
		t.Fatalf("upload: %d", status)
	}
	if processing := knob.capture("processing"); processing["id"] != id || processing["box"] != 12.0 {
		t.Errorf("processing: %v", processing)
	}
	done := knob.capture("done")
	want := map[string]any{
		"type": "capture", "id": id, "state": "done", "box": 12.0, "item": 1.0,
		"short_name": "USB-C Breakout", "detail": "4x · 5V",
		"alternatives": []any{
			map[string]any{"short_name": "USB-C PD Trigger", "detail": "4x"},
			map[string]any{"short_name": "USB-C Socket", "detail": ""},
		},
	}
	if !reflect.DeepEqual(done, want) {
		t.Errorf("done: %v", done)
	}
	boxes := knob.nextOf("boxes")
	if !reflect.DeepEqual(boxes["boxes"], []any{map[string]any{"id": 12.0, "name": "", "count": 1.0}}) || !reflect.DeepEqual(boxes["recent"], []any{12.0}) {
		t.Errorf("boxes after done: %v", boxes)
	}
	if status := s.upload(id); status != http.StatusConflict {
		t.Errorf("a second photo: status %d, want 409", status)
	}

	item, _ := s.store.Item(context.Background(), 1)
	if item.Accepted || item.File == "" || s.photoFiles() != 1 {
		t.Errorf("before accept: %+v, %d photos", item, s.photoFiles())
	}
	knob.say(fmt.Sprintf(`{"type":"accept","id":%q,"choice":1}`, id))
	eventually(t, "the item is kept under the alternative's name", func() bool {
		item, _ := s.store.Item(context.Background(), 1)
		return item.Accepted && item.ShortName == "USB-C PD Trigger" && item.Detail == "4x"
	})
	// Decided is decided.
	if err := s.hub.Discard(id); err != errWrongState {
		t.Errorf("discard after accept: %v", err)
	}
}

func TestCaptureWithoutCameraFailsAtOnce(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	knob := s.knob()
	knob.say(`{"type":"capture","box":"new"}`)
	failed := knob.capture("failed")
	if failed["error"] != "no camera" || failed["box"] != 1.0 || failed["id"] == "" {
		t.Errorf("failed: %v", failed)
	}
	// And no box was made for nothing.
	if boxes, _, _ := s.store.Boxes(context.Background()); len(boxes) != 0 {
		t.Errorf("boxes: %v", boxes)
	}
	status, body := s.call("POST", "/api/captures", map[string]any{"box": 3})
	if status != http.StatusServiceUnavailable || body["error"] != "no camera" || body["state"] != "failed" {
		t.Errorf("over HTTP: %d %v", status, body)
	}
}

func TestCaptureWithoutPhotoFails(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	s.hub.photoTimeout = 30 * time.Millisecond
	knob := s.knob()
	s.camera()
	knob.say(`{"type":"capture","box":2}`)
	id := knob.capture("waiting")["id"].(string)
	if failed := knob.capture("failed"); failed["error"] != "no photo" || failed["id"] != id || failed["box"] != 2.0 {
		t.Errorf("failed: %v", failed)
	}
	if status := s.upload(id); status != http.StatusConflict {
		t.Errorf("a photo that comes too late: status %d", status)
	}
	if status, body := s.call("GET", "/api/captures/"+id, nil); status != 200 || body["state"] != "failed" {
		t.Errorf("asking afterwards: %d %v", status, body)
	}
}

func TestCaptureNotRecognised(t *testing.T) {
	for name, recognizer := range map[string]fakeRecognizer{
		"the model fails":       func(context.Context, []byte, int) (Recognition, error) { return Recognition{}, errFake },
		"the model has no name": func(context.Context, []byte, int) (Recognition, error) { return Recognition{Detail: "3x"}, nil },
		"the model takes too long": func(ctx context.Context, _ []byte, _ int) (Recognition, error) {
			<-ctx.Done()
			return Recognition{}, ctx.Err()
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStation(t, newMemStore(), recognizer)
			s.hub.recognizeTimeout = 50 * time.Millisecond
			knob := s.knob()
			s.camera()
			knob.say(`{"type":"capture","box":2}`)
			id := knob.capture("waiting")["id"].(string)
			s.upload(id)
			if failed := knob.capture("failed"); failed["error"] != "not recognised" {
				t.Errorf("failed: %v", failed)
			}
			if items, _ := s.store.Search(context.Background(), "", 10); len(items) != 0 || s.photoFiles() != 0 {
				t.Errorf("left behind: %d items, %d photos", len(items), s.photoFiles())
			}
		})
	}
}

func TestCaptureIsKeptWhenNobodyDecides(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	s.hub.acceptTimeout = 30 * time.Millisecond
	knob := s.knob()
	s.camera()
	id, item := s.capturedItem(knob, "5")
	eventually(t, "the item is kept with the first guess", func() bool {
		stored, _ := s.store.Item(context.Background(), item)
		return stored.Accepted && stored.ShortName == "USB-C Breakout"
	})
	if err := s.hub.Accept(id, 1); err != errWrongState {
		t.Errorf("accept after the time is up: %v", err)
	}
}

func TestDiscardDeletesItemAndPhoto(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	knob := s.knob()
	s.camera()
	id, item := s.capturedItem(knob, "5")
	knob.nextOf("boxes") // count 1
	knob.say(fmt.Sprintf(`{"type":"discard","id":%q}`, id))
	boxes := knob.nextOf("boxes")
	if !reflect.DeepEqual(boxes["boxes"], []any{map[string]any{"id": 5.0, "name": "", "count": 0.0}}) {
		t.Errorf("boxes after discard: %v", boxes)
	}
	if _, err := s.store.Item(context.Background(), item); err != errNotFound || s.photoFiles() != 0 {
		t.Errorf("after discard: %v, %d photos", err, s.photoFiles())
	}
}

func TestDiscardWhileTheModelLooks(t *testing.T) {
	release := make(chan struct{})
	s := newStation(t, newMemStore(), fakeRecognizer(func(context.Context, []byte, int) (Recognition, error) {
		<-release
		return breakout, nil
	}))
	knob := s.knob()
	s.camera()
	knob.say(`{"type":"capture","box":2}`)
	id := knob.capture("waiting")["id"].(string)
	s.upload(id)
	knob.capture("processing")
	knob.say(fmt.Sprintf(`{"type":"discard","id":%q}`, id))
	if failed := knob.capture("failed"); failed["error"] != "discarded" {
		t.Errorf("failed: %v", failed)
	}
	close(release)
	eventually(t, "the photo is gone", func() bool { return s.photoFiles() == 0 })
	knob.quiet("capture", 50*time.Millisecond)
	if items, _ := s.store.Search(context.Background(), "", 10); len(items) != 0 {
		t.Errorf("items: %v", items)
	}
}

func TestNewBoxGetsTheNextNumber(t *testing.T) {
	store := newMemStore()
	_, _ = store.EnsureBox(context.Background(), 7)
	s := newStation(t, store, nil)
	knob := s.knob()
	s.camera()
	knob.say(`{"type":"capture","box":"new"}`)
	if waiting := knob.capture("waiting"); waiting["box"] != 8.0 {
		t.Errorf("waiting: %v", waiting)
	}
	// What is not a box is not acted on, and does not end the connection.
	for _, bad := range []string{`{"type":"capture","box":0}`, `{"type":"capture","box":"old"}`, `{"type":"capture"}`, `{"type":"capture","box":1.5}`} {
		knob.say(bad)
	}
	knob.say(`{"type":"ping"}`)
	knob.nextOf("pong")
	knob.quiet("capture", 30*time.Millisecond)
}

func TestCaptureOverHTTPWithTokenOrDeviceKey(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	knob := s.knob()
	s.camera()
	status, started := s.call("POST", "/api/captures", map[string]any{"box": 4})
	if status != 200 || started["state"] != "waiting" || started["box"] != 4.0 {
		t.Fatalf("with the token: %d %v", status, started)
	}
	if waiting := knob.capture("waiting"); waiting["id"] != started["id"] {
		t.Errorf("the knob hears %v", waiting)
	}
	status, second := s.request("POST", "/api/captures?key="+testKey, map[string]any{"box": "new"}, nil)
	if status != 200 || second["box"] != 5.0 {
		t.Errorf("with the device key: %d %v", status, second)
	}
	if status, got := s.request("GET", "/api/captures/"+second["id"].(string)+"?key="+testKey, nil, nil); status != 200 || got["state"] != "waiting" {
		t.Errorf("asking with the device key: %d %v", status, got)
	}
	for _, bad := range []any{map[string]any{}, map[string]any{"box": "old"}, map[string]any{"box": -1}, []byte("{")} {
		if status, _ := s.call("POST", "/api/captures", bad); status != 400 {
			t.Errorf("%v: status %d, want 400", bad, status)
		}
	}
	if status, _ := s.call("GET", "/api/captures/nosuch", nil); status != 404 {
		t.Errorf("an unknown capture: %d", status)
	}
}

func TestPhotoUploadIsChecked(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	knob := s.knob()
	s.camera()
	knob.say(`{"type":"capture","box":1}`)
	id := knob.capture("waiting")["id"].(string)
	path := "/api/captures/" + id + "/photo"
	if status, _ := s.request("POST", path, testJPEG, nil); status != 403 {
		t.Errorf("without the key: %d", status)
	}
	if status, _ := s.call("POST", path, testJPEG); status != 403 {
		t.Errorf("with the token instead of the key: %d", status)
	}
	if status, _ := s.request("POST", "/api/captures/000000/photo?key="+testKey, testJPEG, nil); status != 404 {
		t.Errorf("for no capture: %d", status)
	}
	if status, _ := s.request("POST", path+"?key="+testKey, []byte("GIF89a"), nil); status != 415 {
		t.Errorf("not a JPEG: %d", status)
	}
	large := append([]byte{0xff, 0xd8, 0xff}, make([]byte, maxPhoto)...)
	if status, _ := s.request("POST", path+"?key="+testKey, large, nil); status != 413 {
		t.Errorf("too large: %d", status)
	}
	// None of that used the capture up.
	if status := s.upload(id); status != 202 {
		t.Errorf("the real photo: %d", status)
	}
	knob.capture("done")
}

func TestSeveralKnobsAndCameras(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	first, second := s.knob(), s.knob()
	one, two := s.camera(), s.camera()
	first.say(`{"type":"capture","box":3}`)
	id := first.capture("waiting")["id"].(string)
	if second.capture("waiting")["id"] != id || one.nextOf("capture")["id"] != id || two.nextOf("capture")["id"] != id {
		t.Error("not everybody heard of the capture")
	}
	// Both cameras answer; one photo counts.
	statuses := make(chan int, 2)
	for range 2 {
		go func() { statuses <- s.upload(id) }()
	}
	if a, b := <-statuses, <-statuses; a+b != 202+409 {
		t.Errorf("uploads: %d and %d", a, b)
	}
	if first.capture("done")["id"] != id || second.capture("done")["id"] != id {
		t.Error("not everybody heard it is done")
	}
	// The other knob may decide.
	second.say(fmt.Sprintf(`{"type":"accept","id":%q,"choice":0}`, id))
	eventually(t, "accepted", func() bool { item, _ := s.store.Item(context.Background(), 1); return item.Accepted })

	// One camera leaving changes nothing; the last one does.
	one.conn.Close()
	first.quiet("camera", 50*time.Millisecond)
	two.conn.Close()
	if offline := first.nextOf("camera"); offline["online"] != false {
		t.Errorf("after the last camera left: %v", offline)
	}
	if offline := second.nextOf("camera"); offline["online"] != false {
		t.Errorf("the second knob: %v", offline)
	}
	eventually(t, "the cameras are forgotten", func() bool { knobs, cameras := s.hub.Connected(); return knobs == 2 && cameras == 0 })
}

// Many captures at once, from knobs and over HTTP, while devices come and
// go: nothing may be lost, and the race detector must stay quiet.
func TestManyCapturesAtOnce(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	s.hub.acceptTimeout = 20 * time.Millisecond
	s.camera()
	watcher := s.knob()
	const knobs, each = 4, 5
	var all sync.WaitGroup
	for k := range knobs {
		knob := s.knob()
		all.Go(func() {
			for i := range each {
				var started map[string]any
				if i%2 == 0 {
					_, started = s.call("POST", "/api/captures", map[string]any{"box": k + 1})
				} else {
					_, started = s.request("POST", "/api/captures?key="+testKey, map[string]any{"box": k + 1}, nil)
				}
				id, _ := started["id"].(string)
				if started["state"] != "waiting" {
					t.Errorf("not started: %v", started)
					return
				}
				if status := s.upload(id); status != 202 {
					t.Errorf("upload: %d", status)
				}
				done := knob.next("done for "+id, func(m map[string]any) bool { return m["id"] == id && m["state"] == "done" })
				switch i % 3 {
				case 0:
					knob.say(fmt.Sprintf(`{"type":"accept","id":%q,"choice":2}`, id))
				case 1:
					knob.say(fmt.Sprintf(`{"type":"discard","id":%q}`, id))
				default: // left to the clock
					_ = done
				}
			}
		})
	}
	// Devices that come and go meanwhile.
	all.Go(func() {
		for range 10 {
			s.camera().conn.Close()
			s.knob().conn.Close()
		}
	})
	all.Wait()
	// Per knob: captures 0 and 3 accepted, 1 and 4 discarded, 2 kept by the clock.
	eventually(t, "three of five kept per knob, all decided", func() bool {
		items, _ := s.store.Search(context.Background(), "", 100)
		for _, item := range items {
			if !item.Accepted {
				return false
			}
		}
		return len(items) == knobs*3 && s.photoFiles() == knobs*3
	})
	last := watcher.next("the final counts", func(m map[string]any) bool {
		boxes, _ := m["boxes"].([]any)
		if m["type"] != "boxes" || len(boxes) != knobs {
			return false
		}
		for _, box := range boxes {
			if box.(map[string]any)["count"] != 3.0 {
				return false
			}
		}
		return true
	})
	if len(last["recent"].([]any)) != knobs {
		t.Errorf("recent: %v", last["recent"])
	}
}

// ---- the connections themselves ----

func TestPingsAndUnknownMessages(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	for name, d := range map[string]*device{"knob": s.knob(), "camera": s.camera()} {
		// The application's own ping, as the knob sends it every 25 seconds.
		d.say(`{"type":"ping"}`)
		if pong := d.nextOf("pong"); len(pong) != 1 {
			t.Errorf("%s: pong is %v", name, pong)
		}
		// Things this server has not heard of, and things that are not
		// even JSON, are let pass.
		for _, strange := range []string{`{"type":"battery","percent":80}`, `{"type":42}`, `{}`, `ping`, `[1,2]`, `{"type":`} {
			d.say(strange)
		}
		if err := d.frame(opBinary, []byte{1, 2, 3}); err != nil {
			t.Fatal(err)
		}
		// WebSocket's own ping is answered with its own pong, same payload.
		if err := d.frame(opPing, []byte("are you there")); err != nil {
			t.Fatal(err)
		}
		select {
		case payload := <-d.pongs:
			if string(payload) != "are you there" {
				t.Errorf("%s: pong frame carries %q", name, payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no pong frame", name)
		}
		// Still there and still answering.
		d.say(`{"type":"ping"}`)
		d.nextOf("pong")
	}
	// A camera cannot do what a knob does.
	camera, knob := s.camera(), s.knob()
	camera.say(`{"type":"capture","box":1}`)
	camera.say(`{"type":"ping"}`)
	camera.nextOf("pong")
	knob.quiet("capture", 50*time.Millisecond)
}

func TestServerPingsQuietDevices(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	s.hub.pingEvery = 20 * time.Millisecond
	knob := s.knob()
	// The test device answers pings like any WebSocket client; the
	// connection must survive a number of them.
	time.Sleep(100 * time.Millisecond)
	knob.say(`{"type":"ping"}`)
	knob.nextOf("pong")
}

func TestDevicesNeedTheKey(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	for _, path := range []string{"/device", "/camera", "/device?key=wrong", "/camera?key=" + testToken} {
		if d, status := dial(t, s.http.URL, path); d != nil || status != 403 {
			t.Errorf("%s: status %d, want 403", path, status)
		}
	}
	if knobs, cameras := s.hub.Connected(); knobs+cameras != 0 {
		t.Errorf("%d knobs and %d cameras got in", knobs, cameras)
	}
}

// ---- who may do what ----

func TestTokenIsRequired(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	paths := []string{"GET /api/search?q=x", "GET /api/boxes", "GET /api/boxes/1", "PATCH /api/boxes/1", "PATCH /api/items/1", "DELETE /api/items/1", "POST /api/captures", "GET /api/captures/abc", "POST /mcp", "GET /api/nothing"}
	for _, route := range paths {
		method, path, _ := strings.Cut(route, " ")
		for name, headers := range map[string]map[string]string{
			"no token":       nil,
			"a wrong token":  {"Authorization": "Bearer wrong-token-0123456789"},
			"the device key": {"Authorization": "Bearer " + testKey},
			"not a bearer":   {"Authorization": "Basic " + testToken},
			"a wrong cookie": {"Cookie": cookieName + "=" + testToken},
		} {
			if status, body := s.request(method, path, map[string]any{}, headers); status != 401 || body["error"] == nil {
				t.Errorf("%s with %s: status %d %v, want 401", route, name, status, body)
			}
		}
	}
	// The device key in the address opens captures only.
	for _, route := range []string{"GET /api/search?key=" + testKey, "GET /api/boxes?key=" + testKey, "POST /mcp?key=" + testKey, "DELETE /api/items/1?key=" + testKey} {
		method, path, _ := strings.Cut(route, " ")
		if status, _ := s.request(method, path, nil, nil); status != 401 {
			t.Errorf("%s: status %d, want 401", route, status)
		}
	}
	if status, body := s.call("GET", "/api/boxes", nil); status != 200 || body["boxes"] == nil {
		t.Errorf("with the token: %d %v", status, body)
	}
	if status, body := s.request("GET", "/healthz", nil, nil); status != 200 || body["ok"] != true {
		t.Errorf("healthz: %d %v", status, body)
	}
}

func TestLoginGivesACookieTheAPIAccepts(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	login := func(token string, headers map[string]string) *http.Response {
		request, _ := http.NewRequest("POST", s.http.URL+"/login", strings.NewReader(`{"token":"`+token+`"}`))
		for name, value := range headers {
			request.Header.Set(name, value)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response
	}
	if response := login("wrong-token-0123456789", nil); response.StatusCode != 401 || len(response.Cookies()) != 0 {
		t.Errorf("a wrong token: %d, cookies %v", response.StatusCode, response.Cookies())
	}
	response := login(testToken, nil)
	if response.StatusCode != 200 || len(response.Cookies()) != 1 {
		t.Fatalf("the token: %d, cookies %v", response.StatusCode, response.Cookies())
	}
	cookie := response.Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Secure || cookie.MaxAge <= 0 || strings.Contains(cookie.Value, testToken) {
		t.Errorf("the cookie: %+v", cookie)
	}
	if status, body := s.request("GET", "/api/search", nil, map[string]string{"Cookie": cookie.Name + "=" + cookie.Value}); status != 200 || body["items"] == nil {
		t.Errorf("the API with the cookie: %d %v", status, body)
	}
	// Behind HTTPS the cookie is for HTTPS only.
	if cookie := login(testToken, map[string]string{"X-Forwarded-Proto": "https"}).Cookies()[0]; !cookie.Secure {
		t.Errorf("the cookie behind HTTPS: %+v", cookie)
	}
	if out, _ := http.Post(s.http.URL+"/logout", "", nil); len(out.Cookies()) != 1 || out.Cookies()[0].MaxAge >= 0 {
		t.Errorf("logout: %v", out.Cookies())
	}
}

func TestPages(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	get := func(path string) (int, string, http.Header) {
		response, err := http.Get(s.http.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body), response.Header
	}
	status, page, header := get("/")
	if status != 200 || !strings.Contains(page, "<title>stash</title>") || !strings.HasPrefix(header.Get("Content-Type"), "text/html") {
		t.Errorf("the search page: %d %s", status, header.Get("Content-Type"))
	}
	if csp := header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("the search page's policy: %q", csp)
	}
	// The pages bring everything along.
	for _, outside := range []string{"http://", "https://", "//cdn"} {
		if strings.Contains(strings.ReplaceAll(page, "http://www.w3.org/2000/svg", ""), outside) {
			t.Errorf("the search page refers to something outside (%s)", outside)
		}
	}
	if status, _, _ := get("/cam"); status != 403 {
		t.Errorf("/cam without the key: %d", status)
	}
	if status, _, _ := get("/cam?key=" + testToken); status != 403 {
		t.Errorf("/cam with the token for a key: %d", status)
	}
	status, page, _ = get("/cam?key=" + testKey)
	if status != 200 || !strings.Contains(page, "getUserMedia") || strings.Contains(page, testKey) {
		t.Errorf("/cam with the key: %d", status)
	}
	if status, _, _ := get("/nothing"); status != 404 {
		t.Errorf("an unknown page: %d", status)
	}
}

func TestPhotosAreServedByNameOnly(t *testing.T) {
	s := newStation(t, newMemStore(), nil)
	name, err := s.server.photos.Save(testJPEG)
	if err != nil || !validPhotoName(name) {
		t.Fatalf("saved as %q: %v", name, err)
	}
	other, _ := s.server.photos.Save(testJPEG)
	if other == name {
		t.Error("two photos got the same name")
	}
	response, err := http.Get(s.http.URL + "/photos/" + name)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "image/jpeg" || string(body) != string(testJPEG) {
		t.Errorf("the photo: %d %s", response.StatusCode, response.Header.Get("Content-Type"))
	}
	// Something outside the photo directory that must stay out of reach.
	secret := filepath.Join(filepath.Dir(s.dir), "secret.jpg")
	if err := os.WriteFile(secret, testJPEG, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(secret)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, path := range []string{
		"/photos/", "/photos/../secret.jpg", "/photos/..%2Fsecret.jpg", "/photos/%2e%2e/secret.jpg", "/photos/..%5Csecret.jpg",
		"/photos/" + name + "/../../secret.jpg", "/photos/" + strings.ToUpper(name), "/photos/" + strings.TrimSuffix(name, ".jpg"),
		"/photos/" + name + ".part", "/photos/" + strings.Repeat("0", 32) + ".jpg", "/photos//etc/passwd", "/photos/" + name + "%00",
	} {
		request, _ := http.NewRequest("GET", s.http.URL, nil)
		request.URL.Opaque = path // exactly these bytes, not tidied by the client
		response, err := client.Do(request)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 404 || strings.Contains(string(body), "not really a picture") {
			t.Errorf("%s: status %d", path, response.StatusCode)
		}
	}
	if status, _ := s.request("DELETE", "/photos/"+name, nil, nil); status != 405 {
		t.Errorf("deleting a photo over HTTP: %d", status)
	}
	for _, bad := range []string{"", ".jpg", "../x.jpg", strings.Repeat("g", 32) + ".jpg", strings.Repeat("a", 31) + "/.jpg", strings.Repeat("a", 32) + ".jpeg"} {
		if validPhotoName(bad) {
			t.Errorf("%q passes for a photo's name", bad)
		}
	}
}

// ---- the API ----

// stocked is a station with a few things in it.
func stocked(t *testing.T) *station {
	t.Helper()
	store := newMemStore()
	s := newStation(t, store, nil)
	ctx := context.Background()
	for i, item := range []Item{
		{Box: 12, ShortName: "USB-C Breakout", Detail: "4x", Description: "Breakout boards.", Tags: []string{"usb", "platine"}},
		{Box: 12, ShortName: "Heat Shrink Tubes", Detail: "assorted", Description: "Tubing that shrinks.", Tags: []string{"schrumpfschlauch", "isolierung"}},
		{Box: 3, ShortName: "Relay Module", Detail: "2x · 5 V", Description: "Relay boards.", Tags: []string{"relais"}},
	} {
		item.ID, _ = store.ReserveItemID(ctx)
		item.File, _ = s.server.photos.Save(testJPEG)
		if _, err := store.AddItem(ctx, item); err != nil {
			t.Fatal(i, err)
		}
	}
	_, _ = store.RenameBox(ctx, 12, "Electronics misc")
	return s
}

func TestAPI(t *testing.T) {
	s := stocked(t)
	knob := s.knob()
	knob.nextOf("boxes")

	status, body := s.call("GET", "/api/search?q=relais", nil)
	items, _ := body["items"].([]any)
	if status != 200 || len(items) != 1 {
		t.Fatalf("search: %d %v", status, body)
	}
	item := items[0].(map[string]any)
	photo, _ := item["photo"].(string)
	if item["id"] != 3.0 || item["box"] != 3.0 || item["short_name"] != "Relay Module" || item["detail"] != "2x · 5 V" || item["description"] != "Relay boards." ||
		!reflect.DeepEqual(item["tags"], []any{"relais"}) || !strings.HasPrefix(photo, "/photos/") || len(item) != 8 {
		t.Errorf("an item: %v", item)
	}
	if _, err := time.Parse(time.RFC3339, item["stored_at"].(string)); err != nil {
		t.Errorf("stored_at: %v", item["stored_at"])
	}
	if _, body := s.call("GET", "/api/search", nil); len(body["items"].([]any)) != 3 || body["items"].([]any)[0].(map[string]any)["id"] != 3.0 {
		t.Errorf("without a query, the newest first: %v", body)
	}
	if _, body := s.call("GET", "/api/search?limit=2", nil); len(body["items"].([]any)) != 2 {
		t.Errorf("limit: %v", body)
	}
	if status, _ := s.call("GET", "/api/search?limit=many", nil); status != 400 {
		t.Errorf("a limit that is no number: %d", status)
	}

	status, body = s.call("GET", "/api/boxes", nil)
	wantBoxes := []any{map[string]any{"id": 3.0, "name": "", "count": 1.0}, map[string]any{"id": 12.0, "name": "Electronics misc", "count": 2.0}}
	if status != 200 || !reflect.DeepEqual(body["boxes"], wantBoxes) || !reflect.DeepEqual(body["recent"], []any{3.0, 12.0}) {
		t.Errorf("boxes: %d %v", status, body)
	}
	status, body = s.call("GET", "/api/boxes/12", nil)
	if status != 200 || body["name"] != "Electronics misc" || body["count"] != 2.0 || len(body["items"].([]any)) != 2 {
		t.Errorf("one box: %d %v", status, body)
	}
	if status, _ := s.call("GET", "/api/boxes/99", nil); status != 404 {
		t.Errorf("a box that is not there: %d", status)
	}

	// Renaming a box: the knobs hear of it.
	status, body = s.call("PATCH", "/api/boxes/3", map[string]any{"name": "  Relays and  switches "})
	if status != 200 || body["name"] != "Relays and switches" || body["count"] != 1.0 {
		t.Errorf("rename: %d %v", status, body)
	}
	if boxes := knob.nextOf("boxes"); boxes["boxes"].([]any)[0].(map[string]any)["name"] != "Relays and switches" {
		t.Errorf("the knob after the rename: %v", boxes)
	}
	if status, body := s.call("PATCH", "/api/boxes/3", map[string]any{"name": strings.Repeat("ä", 25)}); status != 400 || !strings.Contains(body["error"].(string), "24") {
		t.Errorf("a name too long: %d %v", status, body)
	}
	if status, _ := s.call("PATCH", "/api/boxes/3", map[string]any{"name": strings.Repeat("ä", 24)}); status != 200 {
		t.Errorf("a name of 24 characters: %d", status)
	}
	if status, _ := s.call("PATCH", "/api/boxes/99", map[string]any{"name": "x"}); status != 404 {
		t.Errorf("renaming a box that is not there: %d", status)
	}
	if status, _ := s.call("PATCH", "/api/boxes/3", map[string]any{}); status != 400 {
		t.Errorf("renaming to nothing said: %d", status)
	}

	// Changing an item, field by field.
	status, body = s.call("PATCH", "/api/items/1", map[string]any{"detail": "3x", "tags": []string{"USB", "usb", " Platine "}})
	if status != 200 || body["detail"] != "3x" || body["short_name"] != "USB-C Breakout" || !reflect.DeepEqual(body["tags"], []any{"usb", "platine"}) {
		t.Errorf("patch: %d %v", status, body)
	}
	for _, bad := range []map[string]any{
		{"short_name": ""}, {"short_name": strings.Repeat("x", 21)}, {"detail": strings.Repeat("x", 21)},
		{"box": 0}, {"box": 100000}, {"box": "new"}, {"tags": "usb"},
	} {
		if status, _ := s.call("PATCH", "/api/items/1", bad); status != 400 {
			t.Errorf("patch %v: status %d, want 400", bad, status)
		}
	}
	if status, _ := s.call("PATCH", "/api/items/99", map[string]any{"detail": "x"}); status != 404 {
		t.Errorf("patching an item that is not there: %d", status)
	}

	// Moving it, into a box that does not exist yet.
	status, body = s.call("PATCH", "/api/items/1", map[string]any{"box": 20})
	if status != 200 || body["box"] != 20.0 {
		t.Errorf("move: %d %v", status, body)
	}
	moved := knob.next("boxes with box 20", func(m map[string]any) bool { return m["type"] == "boxes" && len(m["boxes"].([]any)) == 3 })
	if !reflect.DeepEqual(moved["recent"], []any{20.0, 3.0, 12.0}) {
		t.Errorf("recent after the move: %v", moved["recent"])
	}

	// Deleting it takes the photo along.
	before := s.photoFiles()
	if status, _ := s.call("DELETE", "/api/items/1", nil); status != 200 {
		t.Errorf("delete: %d", status)
	}
	if status, _ := s.call("DELETE", "/api/items/1", nil); status != 404 {
		t.Errorf("deleting twice: %d", status)
	}
	if s.photoFiles() != before-1 {
		t.Errorf("photos: %d, were %d", s.photoFiles(), before)
	}
	knob.next("boxes with box 20 empty", func(m map[string]any) bool {
		return m["type"] == "boxes" && m["boxes"].([]any)[2].(map[string]any)["count"] == 0.0
	})
}

// ---- MCP ----

// rpc makes one MCP call and gives the response.
func (s *station) rpc(method string, params any, headers map[string]string) map[string]any {
	s.t.Helper()
	all := map[string]string{"Authorization": "Bearer " + testToken, "Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	for name, value := range headers {
		all[name] = value
	}
	status, body := s.request("POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params}, all)
	if status != 200 || body["jsonrpc"] != "2.0" || body["id"] != 7.0 {
		s.t.Fatalf("%s: status %d, %v", method, status, body)
	}
	return body
}

// tool calls a tool and gives its text and whether it reported an error.
func (s *station) tool(name string, arguments any, headers map[string]string) (string, bool) {
	s.t.Helper()
	response := s.rpc("tools/call", map[string]any{"name": name, "arguments": arguments}, headers)
	result, _ := response["result"].(map[string]any)
	if result == nil {
		s.t.Fatalf("%s: %v", name, response)
	}
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	return text, result["isError"] == true
}

func TestMCPHandshakeAndTools(t *testing.T) {
	s := stocked(t)
	result := s.rpc("initialize", map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}}, nil)["result"].(map[string]any)
	if result["protocolVersion"] != "2025-03-26" || result["serverInfo"].(map[string]any)["name"] != "stash" || !strings.Contains(result["instructions"].(string), "last stored") {
		t.Errorf("initialize: %v", result)
	}
	if result := s.rpc("initialize", map[string]any{"protocolVersion": "1999-01-01"}, nil)["result"].(map[string]any); result["protocolVersion"] != mcpVersions[0] {
		t.Errorf("an unknown version is answered with %v", result["protocolVersion"])
	}
	listed := s.rpc("tools/list", nil, nil)["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, listedTool := range listed {
		tool := listedTool.(map[string]any)
		names = append(names, tool["name"].(string))
		if len(tool["description"].(string)) < 80 || tool["inputSchema"].(map[string]any)["type"] != "object" {
			t.Errorf("tool %v is thinly described", tool["name"])
		}
	}
	if want := []string{"find_item", "list_boxes", "list_box", "move_item", "remove_item", "correct_item", "rename_box"}; !reflect.DeepEqual(names, want) {
		t.Errorf("tools: %v", names)
	}
	if response := s.rpc("ping", nil, nil); response["result"] == nil {
		t.Errorf("ping: %v", response)
	}
	if response := s.rpc("resources/list", nil, nil); response["error"].(map[string]any)["code"] != -32601.0 {
		t.Errorf("an unknown method: %v", response)
	}
	if response := s.rpc("tools/call", map[string]any{"name": "self_destruct"}, nil); response["error"].(map[string]any)["code"] != -32602.0 {
		t.Errorf("an unknown tool: %v", response)
	}

	auth := map[string]string{"Authorization": "Bearer " + testToken}
	// What wants no answer gets none.
	if status, body := s.request("POST", "/mcp", map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}, auth); status != 202 || body != nil {
		t.Errorf("a notification: %d %v", status, body)
	}
	if status, body := s.request("POST", "/mcp", []byte("{nonsense"), auth); status != 400 || body["error"].(map[string]any)["code"] != -32700.0 {
		t.Errorf("nonsense: %d %v", status, body)
	}
	if status, _ := s.request("GET", "/mcp", nil, auth); status != 405 {
		t.Errorf("GET /mcp: %d", status)
	}
	// Several at once.
	request, _ := http.NewRequest("POST", s.http.URL+"/mcp", strings.NewReader(`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/x"},{"jsonrpc":"1.0","id":2,"method":"ping"}]`))
	request.Header.Set("Authorization", "Bearer "+testToken)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	var batch []map[string]any
	_ = json.NewDecoder(response.Body).Decode(&batch)
	response.Body.Close()
	if len(batch) != 2 || batch[0]["result"] == nil || batch[1]["error"].(map[string]any)["code"] != -32600.0 {
		t.Errorf("a batch: %v", batch)
	}
}

func TestMCPFindItem(t *testing.T) {
	s := stocked(t)
	text, isError := s.tool("find_item", map[string]any{"query": "schrumpfschlauch"}, map[string]string{"X-Forwarded-Proto": "https"})
	if isError {
		t.Fatal(text)
	}
	var found struct {
		Matches []map[string]any `json:"matches"`
		Note    string           `json:"note"`
	}
	if err := json.Unmarshal([]byte(text), &found); err != nil || len(found.Matches) != 1 {
		t.Fatalf("find_item says: %s", text)
	}
	match := found.Matches[0]
	today := time.Now().Format("2006-01-02")
	host := strings.TrimPrefix(s.http.URL, "http://")
	if match["id"] != 2.0 || match["short_name"] != "Heat Shrink Tubes" || match["detail"] != "assorted" || match["description"] != "Tubing that shrinks." ||
		match["box"] != 12.0 || match["box_name"] != "Electronics misc" || match["stored_at"] != today ||
		match["location"] != "last stored in box 12 (Electronics misc) on "+today {
		t.Errorf("the match: %v", match)
	}
	photo, _ := match["photo_url"].(string)
	if !strings.HasPrefix(photo, "https://"+host+"/photos/") || !strings.HasSuffix(photo, ".jpg") {
		t.Errorf("the photo's address behind HTTPS: %q", photo)
	}
	// And it leads to the photo.
	if response, err := http.Get(strings.Replace(photo, "https://", "http://", 1)); err != nil || response.StatusCode != 200 {
		t.Errorf("fetching the photo: %v", err)
	}

	// Without a proxy's word, as the request came.
	text, _ = s.tool("find_item", map[string]any{"query": "relais"}, nil)
	if !strings.Contains(text, `"http://`+host+`/photos/`) || !strings.Contains(text, `"last stored in box 3 on `+today+`"`) {
		t.Errorf("find_item says: %s", text)
	}
	// With the public address set, that one.
	s.server.publicURL = "https://stash.example.org"
	text, _ = s.tool("find_item", map[string]any{"query": "relais"}, nil)
	if !strings.Contains(text, `"https://stash.example.org/photos/`) {
		t.Errorf("find_item says: %s", text)
	}

	if text, isError := s.tool("find_item", map[string]any{"query": "unicorn"}, nil); isError || !strings.Contains(text, "Nothing in the inventory matches") {
		t.Errorf("nothing found: %s", text)
	}
	if text, _ := s.tool("find_item", map[string]any{"query": "", "limit": 2}, nil); strings.Count(text, `"id"`) != 2 {
		t.Errorf("the newest two: %s", text)
	}
	if text, isError := s.tool("find_item", map[string]any{"query": 12}, nil); !isError {
		t.Errorf("a query that is a number: %s", text)
	}
}

func TestMCPOtherTools(t *testing.T) {
	s := stocked(t)
	knob := s.knob()
	ctx := context.Background()

	text, isError := s.tool("list_boxes", map[string]any{}, nil)
	if isError || !strings.Contains(text, `"Electronics misc"`) || !strings.Contains(text, `"recently_used"`) {
		t.Errorf("list_boxes: %s", text)
	}
	text, isError = s.tool("list_box", map[string]any{"box": 12}, nil)
	if isError || !strings.Contains(text, "Heat Shrink Tubes") || !strings.Contains(text, "USB-C Breakout") || strings.Contains(text, "Relay") {
		t.Errorf("list_box: %s", text)
	}
	if text, isError := s.tool("list_box", map[string]any{"box": 99}, nil); !isError {
		t.Errorf("list_box of no box: %s", text)
	}

	text, isError = s.tool("move_item", map[string]any{"item": 3, "box": 12}, nil)
	if isError || text != "Recorded: item 3 (Relay Module) is now in box 12 (Electronics misc)." {
		t.Errorf("move_item: %s", text)
	}
	if item, _ := s.store.Item(ctx, 3); item.Box != 12 {
		t.Errorf("after move_item: %+v", item)
	}
	knob.next("the counts after the move", func(m map[string]any) bool {
		return m["type"] == "boxes" && m["boxes"].([]any)[1].(map[string]any)["count"] == 3.0
	})
	for _, bad := range []map[string]any{{"item": 99, "box": 12}, {"item": 3}, {"item": 3, "box": 0}} {
		if text, isError := s.tool("move_item", bad, nil); !isError {
			t.Errorf("move_item %v: %s", bad, text)
		}
	}

	text, isError = s.tool("correct_item", map[string]any{"item": 3, "short_name": "Relay 5 V", "tags": []string{"Relais", "relay"}}, nil)
	if isError || !strings.Contains(text, `"Relay 5 V"`) {
		t.Errorf("correct_item: %s", text)
	}
	if item, _ := s.store.Item(ctx, 3); item.ShortName != "Relay 5 V" || item.Detail != "2x · 5 V" || !reflect.DeepEqual(item.Tags, []string{"relais", "relay"}) || item.Box != 12 {
		t.Errorf("after correct_item: %+v", item)
	}
	if text, isError := s.tool("correct_item", map[string]any{"item": 3, "short_name": "A relay module with a name far too long"}, nil); !isError || !strings.Contains(text, "at most 20") {
		t.Errorf("correct_item with a long name: %s", text)
	}
	if text, isError := s.tool("correct_item", map[string]any{"item": 3}, nil); !isError {
		t.Errorf("correct_item with nothing to correct: %s", text)
	}
	// "box" is not correct_item's to change.
	_, _ = s.tool("correct_item", map[string]any{"item": 3, "detail": "1x", "box": 3}, nil)
	if item, _ := s.store.Item(ctx, 3); item.Box != 12 || item.Detail != "1x" {
		t.Errorf("after correct_item with a box: %+v", item)
	}

	text, isError = s.tool("rename_box", map[string]any{"box": 3, "name": "Spare"}, nil)
	if isError || text != `Box 3 is now called "Spare".` {
		t.Errorf("rename_box: %s", text)
	}
	if text, isError := s.tool("rename_box", map[string]any{"box": 3, "name": strings.Repeat("x", 25)}, nil); !isError {
		t.Errorf("rename_box with a long name: %s", text)
	}
	if text, isError := s.tool("rename_box", map[string]any{"box": 99, "name": "x"}, nil); !isError {
		t.Errorf("rename_box of no box: %s", text)
	}

	before := s.photoFiles()
	text, isError = s.tool("remove_item", map[string]any{"item": 3}, nil)
	if isError || !strings.Contains(text, "Removed item 3 (Relay 5 V)") {
		t.Errorf("remove_item: %s", text)
	}
	if _, err := s.store.Item(ctx, 3); err != errNotFound || s.photoFiles() != before-1 {
		t.Errorf("after remove_item: %v, %d photos", err, s.photoFiles())
	}
	if text, isError := s.tool("remove_item", map[string]any{"item": 3}, nil); !isError {
		t.Errorf("remove_item twice: %s", text)
	}
}
