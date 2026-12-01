// Stash's backend. One process that
//   - holds the WebSocket connections of knobs and cameras   GET  /device?key=..., /camera?key=...
//   - takes the photos and has a vision model name them      POST /api/captures/<id>/photo?key=...
//   - answers where things are                               GET  /api/search and the rest of /api
//   - gives agents the same over MCP (streamable HTTP)       POST /mcp
//   - serves the search page and the phone-as-camera page    GET  /, /cam?key=...
//
// Settings, all from the environment:
//
//	STASH_TOKEN        what people and agents must present, as a bearer token or on the search page
//	STASH_DEVICE_KEY   what knob and camera must present; built into their firmware
//	DATABASE_URL       the Postgres that holds boxes and items
//	STASH_DATA_DIR     where the photos go (default ./data)
//	OPENROUTER_API_KEY lets a model reached over OpenRouter name the items
//	ANTHROPIC_API_KEY  lets Claude name the items directly; without either they are just numbered
//	STASH_MODEL        which model (default claude-opus-5-5, over OpenRouter anthropic/claude-opus-5.5)
//	OPENROUTER_BASE_URL another address for OpenRouter, for tests
//	STASH_SHELF        the shelf the boxes stand on, as columns x rows ("5x5"); knobs then show it
//	STASH_SPEECH_MODEL which model, over OpenRouter, listens to questions asked at the knob (default google/gemini-4-hydrogen)
//	STASH_MODEL_PIXELS the longer side of the copy of a photo the model is shown (default 1024)
//	ANTHROPIC_BASE_URL another address for the Claude API, for tests
//	STASH_PUBLIC_URL   how the outside world reaches this server, for the photo links
//	                   given to agents (default: as the request came in)
//	PORT               default 8080
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // the container has no time zone files of its own; TZ still works
	"unicode/utf8"
)

const (
	version0 = "0.1.0"
	// The largest request that is not a photo.
	maxBody = 64 << 10
	// A knob says "ping" every 25 seconds and every device answers ours;
	// one that is silent for this long has lost its power or its Wi-Fi.
	devicePatience = 90 * time.Second
	cookieName     = "stash_token"
)

//go:embed web/index.html web/cam.html
var pages embed.FS

func same(a, b string) bool {
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// inputError is a mistake of the caller's, to be told to them as it is.
type inputError string

func (e inputError) Error() string { return string(e) }

type server struct {
	store     Store
	hub       *Hub
	photos    *Photos
	token     string
	deviceKey string
	publicURL string   // "" to take it from each request
	listener  Listener // nil if questions cannot be asked by voice
	logf      func(format string, args ...any)
}

// cookieValue is what the search page's cookie holds: not the token
// itself, but something only its holder could have made.
func cookieValue(token string) string {
	sum := sha256.Sum256([]byte("stash cookie\n" + token))
	return hex.EncodeToString(sum[:])
}

// hasToken says whether a request comes from a person or agent who knows
// the token: as a bearer token, or as the cookie the search page got for it.
func (s *server) hasToken(r *http.Request) bool {
	if scheme, given, _ := strings.Cut(r.Header.Get("Authorization"), " "); strings.EqualFold(scheme, "bearer") && same(given, s.token) {
		return true
	}
	cookie, err := r.Cookie(cookieName)
	return err == nil && same(cookie.Value, cookieValue(s.token))
}

// hasKey says whether a request comes from a knob or camera.
func (s *server) hasKey(r *http.Request) bool {
	return same(r.URL.Query().Get("key"), s.deviceKey)
}

// secure says whether the request reached us (or the proxy in front) over HTTPS.
func secure(r *http.Request) bool {
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	return r.TLS != nil || strings.EqualFold(strings.TrimSpace(proto), "https")
}

// baseURL is the address under which the caller of this request can reach
// the server, without a slash at its end.
func (s *server) baseURL(r *http.Request) string {
	if s.publicURL != "" {
		return s.publicURL
	}
	if secure(r) {
		return "https://" + r.Host
	}
	return "http://" + r.Host
}

// readBody reads a request's body up to a limit. On failure it has
// answered the request itself.
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "the body is too large")
		} else {
			writeError(w, http.StatusBadRequest, "the body could not be read")
		}
		return nil, false
	}
	return data, true
}

// readJSON reads a request's JSON body into a value. On failure it has
// answered the request itself.
func readJSON(w http.ResponseWriter, r *http.Request, into any) bool {
	data, ok := readBody(w, r, maxBody)
	if !ok {
		return false
	}
	if err := json.Unmarshal(data, into); err != nil {
		writeError(w, http.StatusBadRequest, "the body is not the JSON expected: "+err.Error())
		return false
	}
	return true
}

// fail answers a request with what went wrong in a store operation.
func (s *server) fail(w http.ResponseWriter, err error) {
	var input inputError
	switch {
	case errors.Is(err, errNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, errWrongState):
		writeError(w, http.StatusConflict, err.Error())
	case errors.As(err, &input):
		writeError(w, http.StatusBadRequest, input.Error())
	default:
		s.logf("request failed: %v", err)
		writeError(w, http.StatusInternalServerError, "something went wrong on the server")
	}
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	route := r.Method + " " + path
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer") // addresses here carry keys
	switch {
	case route == "GET /healthz":
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case route == "GET /":
		s.page(w, r, "web/index.html")
	case route == "GET /cam":
		// The page holds no secret, but without the key it is of no use.
		if !s.hasKey(r) {
			http.Error(w, "open this page as /cam?key=<device key>", http.StatusForbidden)
			return
		}
		s.page(w, r, "web/cam.html")
	case route == "POST /login":
		s.login(w, r)
	case route == "POST /logout":
		http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case path == "/device":
		s.device(w, r, false)
	case path == "/camera":
		s.device(w, r, true)
	case strings.HasPrefix(path, "/photos/"):
		s.photo(w, r)
	case path == "/mcp" || strings.HasPrefix(path, "/api/"):
		s.api(w, r)
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

// page serves one of the built-in web pages.
func (s *server) page(w http.ResponseWriter, r *http.Request, name string) {
	data, _ := pages.ReadFile(name)
	sockets := "ws://" + r.Host
	if secure(r) {
		sockets = "wss://" + r.Host
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	// Everything a page needs is in it or comes from this server.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; "+
		"img-src 'self' data: blob:; media-src 'self' blob:; connect-src 'self' "+sockets+"; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	_, _ = w.Write(data)
}

// login trades the token for the cookie the search page lives on.
func (s *server) login(w http.ResponseWriter, r *http.Request) {
	var given struct {
		Token string `json:"token"`
	}
	if !readJSON(w, r, &given) {
		return
	}
	if !same(strings.TrimSpace(given.Token), s.token) {
		writeError(w, http.StatusUnauthorized, "that is not the token")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: cookieValue(s.token), Path: "/", MaxAge: 365 * 24 * 3600,
		HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// photo serves a photo to whoever knows its name.
func (s *server) photo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "photos can only be fetched")
		return
	}
	file, err := s.photos.Open(strings.TrimPrefix(r.URL.Path, "/photos/"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(w, r, "", info.ModTime(), file)
}

// api is everything under /api and /mcp: who may call what, and the calls.
func (s *server) api(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	route := r.Method + " " + path
	ctx := r.Context()

	// What devices may do: hand in a photo and, for the phone that is
	// camera and knob in one, start a capture and ask how it went.
	if rest, ok := strings.CutPrefix(path, "/api/captures"); ok {
		id, isPhoto := strings.CutSuffix(strings.TrimPrefix(rest, "/"), "/photo")
		switch {
		case isPhoto && r.Method == http.MethodPost:
			if !s.hasKey(r) {
				writeError(w, http.StatusForbidden, "the device key is required")
				return
			}
			s.takePhoto(w, r, id)
			return
		case !isPhoto && (s.hasKey(r) || s.hasToken(r)):
			switch {
			case route == "POST /api/captures":
				var wanted struct {
					Box *boxRef `json:"box"`
				}
				if !readJSON(w, r, &wanted) {
					return
				}
				if wanted.Box == nil {
					writeError(w, http.StatusBadRequest, `box is required: a number or "new"`)
					return
				}
				started := s.hub.Start(ctx, *wanted.Box)
				status := http.StatusOK
				if started["state"] == stateFailed {
					status = http.StatusServiceUnavailable
				}
				writeJSON(w, status, started)
			case r.Method == http.MethodGet && id != "" && !strings.Contains(id, "/"):
				if message, ok := s.hub.Get(id); ok {
					writeJSON(w, http.StatusOK, message)
				} else {
					writeError(w, http.StatusNotFound, "not found")
				}
			default:
				writeError(w, http.StatusNotFound, "not found")
			}
			return
		}
	}

	if !s.hasToken(r) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "a bearer token is required")
		return
	}
	number := func(prefix string) (int, bool) {
		rest, ok := strings.CutPrefix(path, prefix)
		id, err := strconv.Atoi(rest)
		return id, ok && err == nil && id > 0
	}
	switch {
	case path == "/mcp":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeJSON(w, http.StatusMethodNotAllowed, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32000, "Method not allowed."}})
			return
		}
		if data, ok := readBody(w, r, maxBody); ok {
			s.serveMCP(w, r, data)
		}
	case route == "GET /api/search":
		limit := 10
		if given := r.URL.Query().Get("limit"); given != "" {
			n, err := strconv.Atoi(given)
			if err != nil || n < 1 {
				writeError(w, http.StatusBadRequest, "limit must be a number from 1 to 100")
				return
			}
			limit = min(n, 100)
		}
		items, err := s.store.Search(ctx, r.URL.Query().Get("q"), limit)
		if err != nil {
			s.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	case route == "GET /api/boxes":
		boxes, recent, err := s.store.Boxes(ctx)
		if err != nil {
			s.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, boxList("", boxes, recent))
	case strings.HasPrefix(path, "/api/boxes/"):
		id, ok := number("/api/boxes/")
		switch {
		case !ok:
			writeError(w, http.StatusNotFound, "not found")
		case r.Method == http.MethodGet:
			box, items, err := s.store.Box(ctx, id)
			if err != nil {
				s.fail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": box.ID, "name": box.Name, "count": box.Count, "items": items})
		case r.Method == http.MethodPatch:
			var wanted struct {
				Name *string `json:"name"`
			}
			if !readJSON(w, r, &wanted) {
				return
			}
			if wanted.Name == nil {
				writeError(w, http.StatusBadRequest, "name is required")
				return
			}
			box, err := s.renameBox(ctx, id, *wanted.Name)
			if err != nil {
				s.fail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, box)
		default:
			writeError(w, http.StatusMethodNotAllowed, "a box can be fetched or renamed")
		}
	case strings.HasPrefix(path, "/api/items/") && strings.HasSuffix(path, "/recognize"):
		id, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(path, "/api/items/"), "/recognize"))
		switch {
		case err != nil:
			writeError(w, http.StatusNotFound, "not found")
		case r.Method != http.MethodPost:
			writeError(w, http.StatusMethodNotAllowed, "POST to have an item looked at again")
		default:
			s.recognizeAgain(w, r, id)
		}
	case strings.HasPrefix(path, "/api/items/"):
		id, ok := number("/api/items/")
		switch {
		case !ok:
			writeError(w, http.StatusNotFound, "not found")
		case r.Method == http.MethodGet:
			item, err := s.store.Item(ctx, id)
			if err != nil {
				s.fail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, item)
		case r.Method == http.MethodPatch:
			var patch ItemPatch
			if !readJSON(w, r, &patch) {
				return
			}
			item, err := s.updateItem(ctx, id, patch)
			if err != nil {
				s.fail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, item)
		case r.Method == http.MethodDelete:
			if _, err := s.deleteItem(ctx, id); err != nil {
				s.fail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		default:
			writeError(w, http.StatusMethodNotAllowed, "an item can be fetched, changed or deleted")
		}
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

// takePhoto receives the photo a capture is waiting for.
func (s *server) takePhoto(w http.ResponseWriter, r *http.Request, id string) {
	if err := s.hub.Waiting(id); err != nil {
		s.fail(w, err)
		return
	}
	jpeg, ok := readBody(w, r, maxPhoto)
	if !ok {
		return
	}
	if !isJPEG(jpeg) {
		writeError(w, http.StatusUnsupportedMediaType, "the body must be a JPEG")
		return
	}
	if err := s.hub.Photo(id, jpeg); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func within(what, text string, limit int) error {
	if utf8.RuneCountInString(text) > limit {
		return inputError(what + " is at most " + strconv.Itoa(limit) + " characters")
	}
	return nil
}

// updateItem checks and makes a change to an item, for the API and for MCP.
func (s *server) updateItem(ctx context.Context, id int, patch ItemPatch) (Item, error) {
	for _, field := range []*string{patch.ShortName, patch.Detail, patch.Description} {
		if field != nil {
			*field = oneLine(*field)
		}
	}
	switch {
	case patch.ShortName != nil && *patch.ShortName == "":
		return Item{}, inputError("short_name must not be empty")
	case patch.Box != nil && !validBox(*patch.Box):
		return Item{}, inputError("box must be a number from 1 to " + strconv.Itoa(maxBoxNumber))
	}
	var err error
	if patch.ShortName != nil {
		err = errors.Join(err, within("short_name", *patch.ShortName, maxShortName))
	}
	if patch.Detail != nil {
		err = errors.Join(err, within("detail", *patch.Detail, maxDetail))
	}
	if patch.Description != nil {
		err = errors.Join(err, within("description", *patch.Description, maxDescription))
	}
	if err != nil {
		return Item{}, inputError(strings.ReplaceAll(err.Error(), "\n", "; "))
	}
	if patch.Tags != nil {
		tags := tidyTags(*patch.Tags)
		patch.Tags = &tags
	}
	item, err := s.store.UpdateItem(ctx, id, patch)
	if err == nil && patch.Box != nil {
		s.hub.BoxesChanged()
	}
	return item, err
}

// deleteItem removes an item and its photo and gives what it was.
func (s *server) deleteItem(ctx context.Context, id int) (Item, error) {
	item, err := s.store.Item(ctx, id)
	if err != nil {
		return Item{}, err
	}
	file, err := s.store.DeleteItem(ctx, id)
	if err != nil {
		return Item{}, err
	}
	s.photos.Delete(file)
	s.hub.BoxesChanged()
	return item, nil
}

func (s *server) renameBox(ctx context.Context, id int, name string) (Box, error) {
	name = oneLine(name)
	if err := within("name", name, maxBoxName); err != nil {
		return Box{}, err
	}
	box, err := s.store.RenameBox(ctx, id, name)
	if err == nil {
		s.hub.BoxesChanged()
	}
	return box, err
}

// device is the connection of a knob or a camera, for as long as it lasts.
func (s *server) device(w http.ResponseWriter, r *http.Request, camera bool) {
	if !s.hasKey(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	conn, err := upgrade(w, r)
	if err != nil {
		return
	}
	defer conn.Close()
	kind := "knob"
	var c *client
	if camera {
		kind = "camera"
		c = s.hub.AddCamera(conn)
	} else {
		c = s.hub.AddKnob(conn)
	}
	defer s.hub.Remove(c)
	s.logf("a %s connected", kind)
	defer s.logf("a %s disconnected", kind)

	pong := encode(map[string]string{"type": "pong"})
	var speech []byte
	listening := false
	for {
		op, payload, err := conn.Read(devicePatience)
		if err != nil {
			return
		}
		// A knob's recording of a question, between "listen" and "search".
		if op == opBinary && !camera {
			if listening && len(speech)+len(payload) <= maxSpeechBytes {
				speech = append(speech, payload...)
			}
			continue
		}
		if op != opText {
			continue
		}
		var message struct {
			Type   string          `json:"type"`
			Box    json.RawMessage `json:"box"`
			ID     string          `json:"id"`
			Choice int             `json:"choice"`
		}
		// What we do not understand we let pass: a newer device may say
		// things an older server has not heard of.
		if json.Unmarshal(payload, &message) != nil {
			s.logf("the %s says: %.80q", kind, payload)
			continue
		}
		switch {
		case message.Type == "ping":
			c.send(pong)
		case camera:
			// A camera has nothing else to say here; its photos come by POST.
		case message.Type == "capture":
			var box boxRef
			if err := json.Unmarshal(message.Box, &box); err != nil {
				s.logf("the knob asks for a capture into box %.20q", message.Box)
				continue
			}
			s.hub.Start(context.Background(), box)
		case message.Type == "listen":
			speech, listening = speech[:0], true
		case message.Type == "search":
			recording := append([]byte(nil), speech...)
			speech, listening = speech[:0], false
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				c.send(encode(s.answerSpeech(ctx, recording)))
			}()
		case message.Type == "accept":
			_ = s.hub.Accept(message.ID, message.Choice)
		case message.Type == "discard":
			_ = s.hub.Discard(message.ID)
		}
	}
}

func main() {
	token, deviceKey := os.Getenv("STASH_TOKEN"), os.Getenv("STASH_DEVICE_KEY")
	if len(token) < 16 || len(deviceKey) < 16 {
		log.Fatal("STASH_TOKEN and STASH_DEVICE_KEY must be set, to at least 16 characters each")
	}
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		log.Fatal("DATABASE_URL must be set, to a Postgres address")
	}
	dataDir := os.Getenv("STASH_DATA_DIR")
	if dataDir == "" {
		dataDir = "./data"
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	photos, err := openPhotos(dataDir)
	if err != nil {
		log.Fatalf("STASH_DATA_DIR: %v", err)
	}
	ctx := context.Background()
	store, err := openStore(ctx, databaseURL, 30*time.Second)
	if err != nil {
		log.Fatalf("DATABASE_URL: %v", err)
	}
	// Captures a previous run did not see decided: kept, as after 60 seconds.
	if err := store.AcceptAll(ctx); err != nil {
		log.Fatalf("database: %v", err)
	}
	var recognizer Recognizer = stubRecognizer{}
	if key := os.Getenv("OPENROUTER_API_KEY"); key != "" {
		router := newOpenRouterRecognizer(key, os.Getenv("STASH_MODEL"), os.Getenv("OPENROUTER_BASE_URL"))
		recognizer = router
		log.Printf("items are named by %s over OpenRouter", router.model)
	} else if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
		claude := newClaudeRecognizer(key, os.Getenv("STASH_MODEL"), os.Getenv("ANTHROPIC_BASE_URL"))
		recognizer = claude
		log.Printf("items are named by %s", claude.model)
	} else {
		log.Printf("no OPENROUTER_API_KEY or ANTHROPIC_API_KEY: items are only numbered")
	}
	if _, stub := recognizer.(stubRecognizer); !stub {
		side := defaultModelSide
		if wanted, err := strconv.Atoi(os.Getenv("STASH_MODEL_PIXELS")); err == nil && wanted >= 256 {
			side = wanted
		}
		recognizer = shrinking{inner: recognizer, side: side}
		log.Printf("the model is shown photos of at most %d pixels a side", side)
	}
	var listener Listener
	if key := os.Getenv("OPENROUTER_API_KEY"); key != "" {
		heard := newOpenRouterListener(key, os.Getenv("STASH_SPEECH_MODEL"), os.Getenv("OPENROUTER_BASE_URL"))
		listener = heard
		log.Printf("questions asked at the knob are heard by %s over OpenRouter", heard.api.model)
	}
	hub := NewHub(store, recognizer, photos, log.Printf)
	if shelf := os.Getenv("STASH_SHELF"); shelf != "" {
		columns, rows, ok := parseShelf(shelf)
		if !ok {
			log.Fatalf("STASH_SHELF must be columns x rows, like 5x5, with at most 12 each; it is %q", shelf)
		}
		hub.shelfColumns, hub.shelfRows = columns, rows
		log.Printf("the shelf is %d boxes across and %d down", columns, rows)
	}
	httpServer := &http.Server{
		Addr: ":" + port,
		Handler: &server{
			store: store, hub: hub, photos: photos, listener: listener,
			token: token, deviceKey: deviceKey,
			publicURL: strings.TrimRight(os.Getenv("STASH_PUBLIC_URL"), "/"),
			logf:      log.Printf,
		},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	log.Printf("stash listening on %s", port)
	log.Fatal(httpServer.ListenAndServe())
}

// recognizeAgain has the vision model look at an item's photo once more and
// replaces name, detail, description and tags with what it says now. For
// items stored before there was a model, or named wrongly.
func (s *server) recognizeAgain(w http.ResponseWriter, r *http.Request, id int) {
	ctx := r.Context()
	item, err := s.store.Item(ctx, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	file, err := s.photos.Open(item.File)
	if err != nil {
		writeError(w, http.StatusNotFound, "the item has no photo")
		return
	}
	jpeg, err := io.ReadAll(file)
	file.Close()
	if err != nil {
		s.fail(w, err)
		return
	}
	seen, err := s.hub.recognizer.Recognize(ctx, jpeg, id)
	if err != nil {
		s.logf("looking at item %d again: %v", id, err)
		writeError(w, http.StatusBadGateway, "not recognised")
		return
	}
	item, err = s.store.UpdateItem(ctx, id, ItemPatch{
		ShortName: &seen.ShortName, Detail: &seen.Detail, Description: &seen.Description, Tags: &seen.Tags,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.hub.BoxesChanged()
	writeJSON(w, http.StatusOK, item)
}

// parseShelf reads "5x5": boxes across, boxes down.
func parseShelf(text string) (columns, rows int, ok bool) {
	across, down, found := strings.Cut(strings.ToLower(strings.TrimSpace(text)), "x")
	columns, errColumns := strconv.Atoi(strings.TrimSpace(across))
	rows, errRows := strconv.Atoi(strings.TrimSpace(down))
	ok = found && errColumns == nil && errRows == nil && columns >= 1 && columns <= 12 && rows >= 1 && rows <= 12
	return columns, rows, ok
}
