package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// openRouterAPI imitates OpenRouter's chat completions as far as the
// recognizer uses them.
func openRouterAPI(t *testing.T, answer func(call int, w http.ResponseWriter)) (*openRouterRecognizer, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := int(calls.Add(1))
		if r.Method != "POST" || r.URL.Path != "/chat/completions" {
			t.Errorf("asked %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-or-test" {
			t.Errorf("Authorization is %q", got)
		}
		var body struct {
			Model          string `json:"model"`
			ResponseFormat struct {
				Type string `json:"type"`
			} `json:"response_format"`
			Messages []struct {
				Content []struct {
					Type     string `json:"type"`
					ImageURL struct {
						URL string `json:"url"`
					} `json:"image_url"`
				} `json:"content"`
			} `json:"messages"`
		}
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("request is not JSON: %v", err)
		}
		if body.Model != "some/model" || body.ResponseFormat.Type != "json_schema" {
			t.Errorf("asked for model %q, format %q", body.Model, body.ResponseFormat.Type)
		}
		if len(body.Messages) != 1 || len(body.Messages[0].Content) != 2 ||
			!strings.HasPrefix(body.Messages[0].Content[0].ImageURL.URL, "data:image/jpeg;base64,") {
			t.Errorf("the photo is not in the request: %.200s", data)
		}
		answer(call, w)
	}))
	t.Cleanup(api.Close)
	recognizer := newOpenRouterRecognizer("sk-or-test", "some/model", api.URL)
	recognizer.pause = 0
	return recognizer, &calls
}

func completion(w http.ResponseWriter, finish, text string) {
	writeJSON(w, 200, map[string]any{"choices": []any{map[string]any{
		"finish_reason": finish, "message": map[string]any{"role": "assistant", "content": text},
	}}})
}

func TestOpenRouterRecognizer(t *testing.T) {
	recognizer, calls := openRouterAPI(t, func(_ int, w http.ResponseWriter) { completion(w, "stop", relayAnswer) })
	got, err := recognizer.Recognize(context.Background(), testJPEG, 1)
	if err != nil || got.ShortName != "Relay Module" || got.Detail != "2x · 5 V" || len(got.Tags) != 3 || calls.Load() != 1 {
		t.Errorf("got %+v, %v after %d calls", got, err, calls.Load())
	}
}

func TestOpenRouterRecognizerDefaults(t *testing.T) {
	recognizer := newOpenRouterRecognizer("sk-or-test", "", "")
	if recognizer.model != "anthropic/claude-opus-5.5" || recognizer.base != "https://openrouter.ai/api/v1" {
		t.Errorf("defaults are %s at %s", recognizer.model, recognizer.base)
	}
}

func TestOpenRouterRecognizerTriesAgainAndGivesUp(t *testing.T) {
	recognizer, calls := openRouterAPI(t, func(call int, w http.ResponseWriter) {
		if call < 3 {
			writeJSON(w, 429, map[string]any{"error": map[string]any{"code": 429, "message": "slow down"}})
			return
		}
		completion(w, "stop", relayAnswer)
	})
	if got, err := recognizer.Recognize(context.Background(), testJPEG, 1); err != nil || got.ShortName != "Relay Module" || calls.Load() != 3 {
		t.Errorf("got %+v, %v after %d calls", got, err, calls.Load())
	}

	cases := map[string]struct {
		answer func(int, http.ResponseWriter)
		calls  int32
	}{
		"a rejected request is not repeated": {func(_ int, w http.ResponseWriter) {
			writeJSON(w, 401, map[string]any{"error": map[string]any{"code": 401, "message": "no such key"}})
		}, 1},
		"an error with status 200": {func(_ int, w http.ResponseWriter) {
			writeJSON(w, 200, map[string]any{"error": map[string]any{"code": "bad", "message": "the model failed"}})
		}, 1},
		"a busy service is given up on after three tries": {func(_ int, w http.ResponseWriter) {
			writeJSON(w, 502, map[string]any{"error": map[string]any{"code": 502, "message": "oops"}})
		}, 3},
		"an answer cut off":    {func(_ int, w http.ResponseWriter) { completion(w, "length", `{"short_name":"Rel`) }, 1},
		"an answer without it": {func(_ int, w http.ResponseWriter) { completion(w, "stop", "I see a tray.") }, 1},
		"no choices":           {func(_ int, w http.ResponseWriter) { writeJSON(w, 200, map[string]any{"choices": []any{}}) }, 1},
	}
	for name, c := range cases {
		recognizer, calls := openRouterAPI(t, c.answer)
		if got, err := recognizer.Recognize(context.Background(), testJPEG, 1); err == nil || calls.Load() != c.calls {
			t.Errorf("%s: got %+v, %v after %d calls, want an error after %d", name, got, err, calls.Load(), c.calls)
		}
	}
}

func TestAnItemCanBeLookedAtAgain(t *testing.T) {
	store := newMemStore()
	relay := Recognition{ShortName: "Relay Module", Detail: "2x · 5 V", Description: "Relay boards.", Tags: []string{"relay", "relais"}}
	s := newStation(t, store, fakeRecognizer(func(context.Context, []byte, int) (Recognition, error) { return relay, nil }))
	ctx := context.Background()
	item := Item{Box: 2, ShortName: "Item 1", Description: "Not recognised yet", Tags: []string{}}
	item.ID, _ = store.ReserveItemID(ctx)
	item.File, _ = s.server.photos.Save(testJPEG)
	if _, err := store.AddItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	path := "/api/items/" + strconv.Itoa(item.ID) + "/recognize"
	status, body := s.call("POST", path, nil)
	if status != 200 || body["short_name"] != "Relay Module" || body["detail"] != "2x · 5 V" || body["box"] != float64(2) {
		t.Errorf("got %d %v", status, body)
	}
	if status, _ := s.call("GET", path, nil); status != 405 {
		t.Errorf("GET gave %d", status)
	}
	if status, _ := s.call("POST", "/api/items/999/recognize", nil); status != 404 {
		t.Errorf("an item that is not there gave %d", status)
	}
	if status, _ := s.request("POST", path, nil, nil); status != 401 {
		t.Errorf("without the token it gave %d", status)
	}
}

func TestPreviewGoesToKnobsThatAskForIt(t *testing.T) {
	// A picture that is red on the left and blue on the right.
	picture := image.NewRGBA(image.Rect(0, 0, 320, 240))
	for y := range 240 {
		for x := range 320 {
			if x < 160 {
				picture.Set(x, y, color.RGBA{255, 0, 0, 255})
			} else {
				picture.Set(x, y, color.RGBA{0, 0, 255, 255})
			}
		}
	}
	var data bytes.Buffer
	if err := jpeg.Encode(&data, picture, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	pieces, err := previewPieces(data.Bytes())
	if err != nil || len(pieces) != previewSide/previewRows {
		t.Fatalf("%d pieces, %v", len(pieces), err)
	}
	for i, piece := range pieces {
		if len(piece) != 3+previewRows*previewSide*2 || piece[0] != 1 || int(piece[1]) != i*previewRows || piece[2] != previewRows {
			t.Fatalf("piece %d: %d bytes, head %v", i, len(piece), piece[:3])
		}
	}
	leftmost, rightmost := pieces[0][3:5], pieces[0][3+(previewSide-1)*2:3+previewSide*2]
	if leftmost[0]&0xF8 != 0xF8 || rightmost[1]&0x1F != 0x1F || rightmost[0]&0xF8 != 0 {
		t.Errorf("left pixel %x, right pixel %x", leftmost, rightmost)
	}
	if _, err := previewPieces([]byte("not a picture")); err == nil {
		t.Error("something that is no JPEG was taken")
	}

	s := newStation(t, newMemStore(), nil)
	asking := &client{out: make(chan []byte, 64), preview: true}
	other := &client{out: make(chan []byte, 64)}
	behind := &client{out: make(chan []byte, 8), preview: true} // no room for a whole picture
	s.hub.mu.Lock()
	for _, c := range []*client{asking, other, behind} {
		s.hub.knobs[c] = struct{}{}
	}
	s.hub.mu.Unlock()
	s.hub.Preview(data.Bytes())
	s.hub.Preview(data.Bytes()) // too soon after the first: not passed on
	if len(asking.out) != len(pieces) || len(other.out) != 0 || len(behind.out) != 0 {
		t.Errorf("pieces queued: %d for the knob that asked, %d for one that did not, %d for one that is behind",
			len(asking.out), len(other.out), len(behind.out))
	}
	s.hub.mu.Lock()
	for _, c := range []*client{asking, other, behind} {
		delete(s.hub.knobs, c)
	}
	s.hub.mu.Unlock()
}

func TestPhotosAreShrunkForTheModel(t *testing.T) {
	picture := image.NewRGBA(image.Rect(0, 0, 1600, 1200))
	for y := range 1200 {
		for x := range 1600 {
			if x < 800 {
				picture.Set(x, y, color.RGBA{255, 0, 0, 255})
			} else {
				picture.Set(x, y, color.RGBA{0, 0, 255, 255})
			}
		}
	}
	var big bytes.Buffer
	if err := jpeg.Encode(&big, picture, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	small, err := jpeg.Decode(bytes.NewReader(shrink(big.Bytes(), 1024)))
	if err != nil {
		t.Fatal(err)
	}
	if size := small.Bounds().Size(); size.X != 1024 || size.Y != 768 {
		t.Errorf("shrunk to %v", size)
	}
	if r, _, b, _ := small.At(100, 400).RGBA(); r>>8 < 200 || b>>8 > 60 {
		t.Errorf("the left is no longer red: %d %d", r>>8, b>>8)
	}
	if r, _, b, _ := small.At(900, 400).RGBA(); b>>8 < 200 || r>>8 > 60 {
		t.Errorf("the right is no longer blue: %d %d", r>>8, b>>8)
	}
	// Upright photos keep their shape, small ones and things that are no photos are left alone.
	upright := image.NewRGBA(image.Rect(0, 0, 600, 2000))
	var tall bytes.Buffer
	_ = jpeg.Encode(&tall, upright, nil)
	if config, _ := jpeg.DecodeConfig(bytes.NewReader(shrink(tall.Bytes(), 1024))); config.Width != 307 || config.Height != 1024 {
		t.Errorf("an upright photo became %dx%d", config.Width, config.Height)
	}
	if !bytes.Equal(shrink(big.Bytes(), 1600), big.Bytes()) || !bytes.Equal(shrink(testJPEG, 1024), testJPEG) {
		t.Error("a photo that needed no shrinking was changed")
	}
	// And the recognizer behind it gets the small one.
	var got int
	seen := shrinking{side: 1024, inner: fakeRecognizer(func(_ context.Context, photo []byte, _ int) (Recognition, error) {
		got = len(photo)
		return Recognition{ShortName: "x"}, nil
	})}
	if _, err := seen.Recognize(context.Background(), big.Bytes(), 1); err != nil || got == 0 || got >= big.Len() {
		t.Errorf("the model got %d bytes of %d, %v", got, big.Len(), err)
	}
}
