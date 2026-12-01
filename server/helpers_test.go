package main

// What the tests share: a store that lives in memory, a recognizer that
// says what it is told to, a WebSocket client, and a server made of them.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testToken = "test-token-0123456789"
	testKey   = "test-device-key-0123456789"
)

// A JPEG as far as the server checks.
var testJPEG = append([]byte{0xff, 0xd8, 0xff, 0xe0}, []byte("not really a picture")...)

// memStore is a Store without a database.
type memStore struct {
	mu       sync.Mutex
	boxes    map[int]*memBox
	items    map[int]Item
	nextItem int
	uses     int
}

type memBox struct {
	name string
	used int // 0: never; else the higher the more recent
}

func newMemStore() *memStore {
	return &memStore{boxes: map[int]*memBox{}, items: map[int]Item{}}
}

func (m *memStore) use(box int) {
	if m.boxes[box] == nil {
		m.boxes[box] = &memBox{}
	}
	m.uses++
	m.boxes[box].used = m.uses
}

func (m *memStore) Boxes(context.Context) ([]Box, []int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	boxes, recent := []Box{}, []int{}
	for id, box := range m.boxes {
		count := 0
		for _, item := range m.items {
			if item.Box == id {
				count++
			}
		}
		boxes = append(boxes, Box{ID: id, Name: box.name, Count: count})
		if box.used > 0 {
			recent = append(recent, id)
		}
	}
	slices.SortFunc(boxes, func(a, b Box) int { return a.ID - b.ID })
	slices.SortFunc(recent, func(a, b int) int { return m.boxes[b].used - m.boxes[a].used })
	return boxes, recent[:min(len(recent), recentBoxes)], nil
}

func (m *memStore) newestFirst(keep func(Item) bool) []Item {
	items := []Item{}
	for _, item := range m.items {
		if keep(item) {
			items = append(items, item)
		}
	}
	slices.SortFunc(items, func(a, b Item) int { return b.ID - a.ID })
	return items
}

func (m *memStore) Box(_ context.Context, id int) (Box, []Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	box := m.boxes[id]
	if box == nil {
		return Box{}, nil, errNotFound
	}
	items := m.newestFirst(func(item Item) bool { return item.Box == id })
	return Box{ID: id, Name: box.name, Count: len(items)}, items, nil
}

func (m *memStore) EnsureBox(_ context.Context, id int) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.boxes[id] != nil {
		return false, nil
	}
	m.boxes[id] = &memBox{}
	return true, nil
}

func (m *memStore) nextBox() int {
	next := 1
	for id := range m.boxes {
		next = max(next, id+1)
	}
	return next
}

func (m *memStore) NextBoxID(context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nextBox(), nil
}

func (m *memStore) NewBox(context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextBox()
	m.boxes[id] = &memBox{}
	return id, nil
}

func (m *memStore) RenameBox(_ context.Context, id int, name string) (Box, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.boxes[id] == nil {
		return Box{}, errNotFound
	}
	m.boxes[id].name = name
	return Box{ID: id, Name: name, Count: len(m.newestFirst(func(item Item) bool { return item.Box == id }))}, nil
}

func (m *memStore) ReserveItemID(context.Context) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextItem++
	return m.nextItem, nil
}

func (m *memStore) AddItem(_ context.Context, item Item) (Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item.StoredAt = time.Now()
	if item.Tags == nil {
		item.Tags = []string{}
	}
	if item.File != "" {
		item.Photo = "/photos/" + item.File
	}
	m.items[item.ID] = item
	m.use(item.Box)
	return item, nil
}

func (m *memStore) Item(_ context.Context, id int) (Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.items[id]
	if !ok {
		return Item{}, errNotFound
	}
	return item, nil
}

func (m *memStore) UpdateItem(_ context.Context, id int, patch ItemPatch) (Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.items[id]
	if !ok {
		return Item{}, errNotFound
	}
	if patch.ShortName != nil {
		item.ShortName = *patch.ShortName
	}
	if patch.Detail != nil {
		item.Detail = *patch.Detail
	}
	if patch.Description != nil {
		item.Description = *patch.Description
	}
	if patch.Tags != nil {
		item.Tags = *patch.Tags
	}
	if patch.Box != nil && *patch.Box != item.Box {
		item.Box, item.StoredAt = *patch.Box, time.Now()
		m.use(item.Box)
	}
	m.items[id] = item
	return item, nil
}

func (m *memStore) AcceptItem(_ context.Context, id int, choice int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.items[id]
	if !ok {
		return errNotFound
	}
	if choice >= 1 && choice <= len(item.Alternatives) {
		item.ShortName, item.Detail = item.Alternatives[choice-1].ShortName, item.Alternatives[choice-1].Detail
	}
	item.Accepted = true
	m.items[id] = item
	return nil
}

func (m *memStore) AcceptAll(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, item := range m.items {
		item.Accepted = true
		m.items[id] = item
	}
	return nil
}

func (m *memStore) DeleteItem(_ context.Context, id int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	item, ok := m.items[id]
	if !ok {
		return "", errNotFound
	}
	delete(m.items, id)
	return item.File, nil
}

// Search here is the plainest thing: items that contain one of the words.
// How the real one ranks is tested against Postgres.
func (m *memStore) Search(_ context.Context, query string, limit int) ([]Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	terms := searchTerms(query)
	items := m.newestFirst(func(item Item) bool {
		text := strings.ToLower(item.ShortName + " " + item.Detail + " " + item.Description + " " + strings.Join(item.Tags, " "))
		return strings.TrimSpace(query) == "" || slices.ContainsFunc(terms, func(term string) bool { return strings.Contains(text, term) })
	})
	return items[:min(len(items), limit)], nil
}

// fakeRecognizer answers with whatever its function says.
type fakeRecognizer func(ctx context.Context, jpeg []byte, number int) (Recognition, error)

func (f fakeRecognizer) Recognize(ctx context.Context, jpeg []byte, number int) (Recognition, error) {
	return f(ctx, jpeg, number)
}

// breakout is what the fake vision model sees unless told otherwise.
var breakout = Recognition{
	ShortName: "USB-C Breakout", Detail: "4x · 5V",
	Description: "Small breakout boards for USB-C sockets.",
	Tags:        []string{"usb-c", "breakout", "platine", "adapter"},
	Alternatives: []Alternative{
		{ShortName: "USB-C PD Trigger", Detail: "4x"},
		{ShortName: "USB-C Socket", Detail: ""},
	},
}

// station is a whole server for a test, with its parts in reach.
type station struct {
	t      *testing.T
	server *server
	hub    *Hub
	store  Store
	http   *httptest.Server
	dir    string
}

func newStation(t *testing.T, store Store, recognizer Recognizer) *station {
	t.Helper()
	dir := t.TempDir()
	photos, err := openPhotos(dir)
	if err != nil {
		t.Fatal(err)
	}
	if recognizer == nil {
		recognizer = fakeRecognizer(func(context.Context, []byte, int) (Recognition, error) { return breakout, nil })
	}
	// A knob's or camera's connection may still be closing when the test is
	// over, and a test must not be written to after it has ended.
	var logging sync.Mutex
	over := false
	logf := func(format string, args ...any) {
		logging.Lock()
		defer logging.Unlock()
		if !over {
			t.Logf(format, args...)
		}
	}
	t.Cleanup(func() {
		logging.Lock()
		over = true
		logging.Unlock()
	})
	hub := NewHub(store, recognizer, photos, logf)
	// Long enough that a slow machine does not trip them by accident;
	// the tests about time passing set their own.
	hub.photoTimeout, hub.acceptTimeout, hub.recognizeTimeout = 20*time.Second, 20*time.Second, 5*time.Second
	s := &server{store: store, hub: hub, photos: photos, token: testToken, deviceKey: testKey, logf: logf}
	web := httptest.NewServer(s)
	t.Cleanup(web.Close)
	return &station{t: t, server: s, hub: hub, store: store, http: web, dir: dir}
}

// photoFiles counts the photos on disk.
func (s *station) photoFiles() int {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		s.t.Fatal(err)
	}
	return len(entries)
}

// call makes a request with the token and gives status and decoded body.
func (s *station) call(method, path string, body any) (int, map[string]any) {
	s.t.Helper()
	return s.request(method, path, body, map[string]string{"Authorization": "Bearer " + testToken})
}

func (s *station) request(method, path string, body any, headers map[string]string) (int, map[string]any) {
	s.t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(b)
	default:
		data, _ := json.Marshal(b)
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequest(method, s.http.URL+path, reader)
	if err != nil {
		s.t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		s.t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	var decoded map[string]any
	_ = json.Unmarshal(data, &decoded)
	return response.StatusCode, decoded
}

// upload hands in a capture's photo as a camera would.
func (s *station) upload(id string) int {
	s.t.Helper()
	status, _ := s.request("POST", "/api/captures/"+id+"/photo?key="+testKey, testJPEG, nil)
	return status
}

// device is a knob or a camera: a WebSocket client whose incoming
// messages are queued for the test to look at.
type device struct {
	t        *testing.T
	conn     net.Conn
	messages chan map[string]any
	pongs    chan []byte
	write    sync.Mutex
}

func (s *station) connect(path string) *device {
	s.t.Helper()
	count := func() int {
		s.hub.mu.Lock()
		defer s.hub.mu.Unlock()
		return len(s.hub.knobs) + len(s.hub.cameras)
	}
	before := count()
	d, status := dial(s.t, s.http.URL, path+"?key="+testKey)
	if d == nil {
		s.t.Fatalf("connecting to %s: status %d", path, status)
	}
	// The server answers the opening before it has taken the device in;
	// wait until it has, or a capture started next may find no camera.
	for deadline := time.Now().Add(5 * time.Second); count() == before && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	return d
}

func (s *station) knob() *device   { s.t.Helper(); return s.connect("/device") }
func (s *station) camera() *device { s.t.Helper(); return s.connect("/camera") }

// dial opens a WebSocket; without success it gives the status instead.
func dial(t *testing.T, base, path string) (*device, int) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: stash.test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n\r\n", path, key)
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		conn.Close()
		return nil, response.StatusCode
	}
	if response.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		t.Fatal("the server's handshake answer is wrong")
	}
	d := &device{t: t, conn: conn, messages: make(chan map[string]any, 256), pongs: make(chan []byte, 16)}
	t.Cleanup(func() { conn.Close() })
	go d.read(reader)
	return d, response.StatusCode
}

func (d *device) read(reader *bufio.Reader) {
	defer close(d.messages)
	for {
		var head [2]byte
		if _, err := io.ReadFull(reader, head[:]); err != nil {
			return
		}
		size := uint64(head[1] & 0x7f)
		switch size {
		case 126:
			var long [2]byte
			_, _ = io.ReadFull(reader, long[:])
			size = uint64(binary.BigEndian.Uint16(long[:]))
		case 127:
			var long [8]byte
			_, _ = io.ReadFull(reader, long[:])
			size = binary.BigEndian.Uint64(long[:])
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(reader, payload); err != nil {
			return
		}
		switch head[0] & 0x0f {
		case opText:
			var message map[string]any
			if json.Unmarshal(payload, &message) == nil {
				d.messages <- message
			}
		case opPing:
			_ = d.frame(opPong, payload)
		case opPong:
			d.pongs <- payload
		case opClose:
			return
		}
	}
}

// frame sends one frame, scrambled as clients must.
func (d *device) frame(op byte, payload []byte) error {
	frame := []byte{0x80 | op}
	if len(payload) < 126 {
		frame = append(frame, 0x80|byte(len(payload)))
	} else {
		frame = append(frame, 0x80|126, byte(len(payload)>>8), byte(len(payload)))
	}
	mask := [4]byte{1, 2, 3, 4}
	frame = append(frame, mask[:]...)
	for i, b := range payload {
		frame = append(frame, b^mask[i%4])
	}
	d.write.Lock()
	defer d.write.Unlock()
	_, err := d.conn.Write(frame)
	return err
}

func (d *device) say(message string) {
	d.t.Helper()
	if err := d.frame(opText, []byte(message)); err != nil {
		d.t.Fatalf("sending %s: %v", message, err)
	}
}

// next gives the next message that fits, letting others pass.
func (d *device) next(what string, fits func(map[string]any) bool) map[string]any {
	d.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case message, open := <-d.messages:
			if !open {
				d.t.Fatalf("the connection ended while waiting for %s", what)
			}
			if fits(message) {
				return message
			}
		case <-timeout:
			d.t.Fatalf("no %s within 5 seconds", what)
		}
	}
}

func (d *device) nextOf(kind string) map[string]any {
	d.t.Helper()
	return d.next("message of type "+kind, func(m map[string]any) bool { return m["type"] == kind })
}

// capture gives the next capture message in the given state.
func (d *device) capture(state string) map[string]any {
	d.t.Helper()
	return d.next("capture that is "+state, func(m map[string]any) bool { return m["type"] == "capture" && m["state"] == state })
}

// quiet says that nothing of this type arrives for a little while.
func (d *device) quiet(kind string, during time.Duration) {
	d.t.Helper()
	timeout := time.After(during)
	for {
		select {
		case message, open := <-d.messages:
			if open && message["type"] == kind {
				d.t.Fatalf("unexpected message: %v", message)
			}
			if !open {
				return
			}
		case <-timeout:
			return
		}
	}
}

// eventually waits for something that happens a moment after a message.
func eventually(t *testing.T, what string, happened func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if happened() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// capturedItem runs one capture into a box from tap to done and gives the
// capture's id and the item's.
func (s *station) capturedItem(knob *device, box string) (string, int) {
	s.t.Helper()
	knob.say(`{"type":"capture","box":` + box + `}`)
	id := knob.capture("waiting")["id"].(string)
	if status := s.upload(id); status != http.StatusAccepted {
		s.t.Fatalf("upload: status %d", status)
	}
	done := knob.next("done for "+id, func(m map[string]any) bool { return m["id"] == id && m["state"] == "done" })
	return id, int(done["item"].(float64))
}

var errFake = errors.New("the fake fails on purpose")
