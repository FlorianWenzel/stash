package main

// The station: the knobs and cameras that are connected right now, and the
// captures going on between them.
//
// One capture, from tap to stored item:
//
//	waiting ──photo arrives──▶ processing ──named──▶ done ──accept, or 60 s──▶ kept
//	   │ 15 s                      │ no name            └──discard──▶ deleted
//	   ▼                           ▼
//	failed "no photo"          failed "not recognised"

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"
)

const (
	stateWaiting    = "waiting"
	stateProcessing = "processing"
	stateDone       = "done"
	stateFailed     = "failed"

	// What a failed capture says; short enough for the knob's display.
	errNoCamera      = "no camera"
	errNoPhoto       = "no photo"
	errNotRecognised = "not recognised"
	errNotSaved      = "not saved" // the disk or the database let us down
	errDiscarded     = "discarded" // given up by a knob before it was done
)

var errWrongState = errors.New("the capture is not in a state for that")

// boxRef is the box a capture is for: a number, or "new".
type boxRef struct {
	New bool
	ID  int
}

func (b *boxRef) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if string(data) == `"new"` {
		*b = boxRef{New: true}
		return nil
	}
	id, err := strconv.Atoi(string(data))
	if err != nil || !validBox(id) {
		return errors.New(`box must be a number from 1 to ` + strconv.Itoa(maxBoxNumber) + ` or "new"`)
	}
	*b = boxRef{ID: id}
	return nil
}

func validBox(id int) bool { return id >= 1 && id <= maxBoxNumber }

// client is one connected knob or camera. Messages for it are queued and
// written by its own goroutine, so that a slow device holds nobody up.
type client struct {
	conn   *wsConn
	out    chan []byte
	camera bool
	// A knob that wants to be shown what the camera sees.
	preview bool
}

// send queues a message. A device that has fallen this far behind is cut
// off; it will connect again and be told the present state.
func (c *client) send(message []byte) {
	select {
	case c.out <- message:
	default:
		c.conn.Close()
	}
}

// write sends what is queued, and now and then a ping, so that a device
// that has silently gone is noticed. It ends when the queue is closed.
func (c *client) write(pingEvery time.Duration) {
	ticker := time.NewTicker(pingEvery)
	defer ticker.Stop()
	broken := false
	for {
		var err error
		select {
		case message, open := <-c.out:
			if !open {
				return
			}
			if !broken {
				// Everything said in words is JSON; the pieces of a
				// preview picture start with a byte that JSON never does.
				op := byte(opText)
				if len(message) > 0 && message[0] != '{' {
					op = opBinary
				}
				err = c.conn.Write(op, message)
			}
		case <-ticker.C:
			if !broken {
				err = c.conn.Write(opPing, nil)
			}
		}
		if err != nil {
			broken = true
			c.conn.Close() // ends the reading loop, which then removes us
		}
	}
}

type capture struct {
	id      string
	box     int
	state   string
	err     string
	item    Item // once done
	settled bool // accepted or discarded
	timer   *time.Timer
}

// message is the capture as knobs are told about it.
func (c *capture) message() map[string]any {
	m := map[string]any{"type": "capture", "id": c.id, "state": c.state, "box": c.box}
	switch c.state {
	case stateDone:
		alternatives := c.item.Alternatives
		if alternatives == nil {
			alternatives = []Alternative{}
		}
		m["item"], m["short_name"], m["detail"], m["alternatives"] = c.item.ID, c.item.ShortName, c.item.Detail, alternatives
	case stateFailed:
		m["error"] = c.err
	}
	return m
}

type Hub struct {
	store      Store
	recognizer Recognizer
	photos     *Photos
	logf       func(format string, args ...any)

	photoTimeout     time.Duration // from the tap to the photo's arrival
	acceptTimeout    time.Duration // from the name to keeping it unasked
	recognizeTimeout time.Duration // how long the vision model may take
	retain           time.Duration // how long a finished capture can still be asked about
	pingEvery        time.Duration

	// boxesMu puts the lists of boxes sent to knobs in the order in which
	// they were read from the store. Taken before mu, never after.
	boxesMu sync.Mutex

	// When a preview picture was last passed on (under mu).
	lastPreview time.Time

	mu       sync.Mutex
	knobs    map[*client]struct{}
	cameras  map[*client]struct{}
	captures map[string]*capture
}

func NewHub(store Store, recognizer Recognizer, photos *Photos, logf func(string, ...any)) *Hub {
	return &Hub{
		store: store, recognizer: recognizer, photos: photos, logf: logf,
		photoTimeout:     15 * time.Second,
		acceptTimeout:    60 * time.Second,
		recognizeTimeout: 60 * time.Second,
		retain:           10 * time.Minute,
		pingEvery:        30 * time.Second,
		knobs:            map[*client]struct{}{},
		cameras:          map[*client]struct{}{},
		captures:         map[string]*capture{},
	}
}

func encode(value any) []byte {
	data, _ := json.Marshal(value)
	return data
}

// toKnobs sends to every knob. The caller holds mu.
func (h *Hub) toKnobs(value any) {
	message := encode(value)
	for knob := range h.knobs {
		knob.send(message)
	}
}

// AddKnob takes a knob in and tells it the boxes and whether there is a camera.
func (h *Hub) AddKnob(conn *wsConn) *client {
	c := &client{conn: conn, out: make(chan []byte, 64)}
	h.boxesMu.Lock()
	defer h.boxesMu.Unlock()
	boxes := h.boxesMessage()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.knobs[c] = struct{}{}
	if boxes != nil {
		c.send(boxes)
	}
	c.send(encode(map[string]any{"type": "camera", "online": len(h.cameras) > 0}))
	go c.write(h.pingEvery)
	return c
}

// AddCamera takes a camera in; the knobs hear of the first one.
func (h *Hub) AddCamera(conn *wsConn) *client {
	c := &client{conn: conn, out: make(chan []byte, 16), camera: true}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cameras[c] = struct{}{}
	if len(h.cameras) == 1 {
		h.toKnobs(map[string]any{"type": "camera", "online": true})
	}
	go c.write(h.pingEvery)
	return c
}

// Remove forgets a device whose connection has ended; the knobs hear when
// the last camera has gone.
func (h *Hub) Remove(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.camera {
		if _, known := h.cameras[c]; !known {
			return
		}
		delete(h.cameras, c)
		if len(h.cameras) == 0 {
			h.toKnobs(map[string]any{"type": "camera", "online": false})
		}
	} else {
		if _, known := h.knobs[c]; !known {
			return
		}
		delete(h.knobs, c)
	}
	close(c.out)
}

// Connected says how many knobs and cameras there are.
func (h *Hub) Connected() (knobs, cameras int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.knobs), len(h.cameras)
}

// boxesMessage reads the boxes and writes them as the knobs want them.
func (h *Hub) boxesMessage() []byte {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	boxes, recent, err := h.store.Boxes(ctx)
	if err != nil {
		h.logf("reading the boxes: %v", err)
		return nil
	}
	return encode(boxList("boxes", boxes, recent))
}

// boxList is the list of boxes as knobs and the API give it.
func boxList(kind string, boxes []Box, recent []int) map[string]any {
	if boxes == nil {
		boxes = []Box{}
	}
	if recent == nil {
		recent = []int{}
	}
	list := map[string]any{"boxes": boxes, "recent": recent}
	if kind != "" {
		list["type"] = kind
	}
	return list
}

// BoxesChanged tells the knobs the boxes anew. To be called after anything
// that adds a box, renames one or changes how many items one holds.
func (h *Hub) BoxesChanged() {
	h.boxesMu.Lock()
	defer h.boxesMu.Unlock()
	message := h.boxesMessage()
	if message == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for knob := range h.knobs {
		knob.send(message)
	}
}

// newID is a capture's name: six hex digits nobody else has right now. The
// caller holds mu.
func (h *Hub) newID() string {
	for {
		var random [3]byte
		_, _ = rand.Read(random[:])
		id := hex.EncodeToString(random[:])
		if _, taken := h.captures[id]; !taken {
			return id
		}
	}
}

// forgetLater drops a finished capture after a while. The caller holds mu.
func (h *Hub) forgetLater(c *capture) {
	time.AfterFunc(h.retain, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.captures, c.id)
	})
}

// failNew records and announces a capture that failed before it began.
// The caller holds mu.
func (h *Hub) failNew(box int, reason string) map[string]any {
	c := &capture{id: h.newID(), box: box, state: stateFailed, err: reason}
	h.captures[c.id] = c
	h.toKnobs(c.message())
	h.forgetLater(c)
	return c.message()
}

// Start begins a capture for a box and gives its first message: waiting,
// or failed when there is no camera to take the photo.
func (h *Hub) Start(ctx context.Context, ref boxRef) map[string]any {
	_, cameras := h.Connected()
	if cameras == 0 {
		// Do not make a new box for a capture that cannot happen; say
		// which number it would have been.
		box := ref.ID
		if ref.New {
			box, _ = h.store.NextBoxID(ctx)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.failNew(box, errNoCamera)
	}
	box, created, err := ref.ID, false, error(nil)
	if ref.New {
		box, err = h.store.NewBox(ctx)
		created = true
	} else {
		created, err = h.store.EnsureBox(ctx, box)
	}
	if err != nil {
		h.logf("making box %d: %v", box, err)
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.failNew(box, errNotSaved)
	}
	if created {
		h.BoxesChanged()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.cameras) == 0 { // it left in the meantime
		return h.failNew(box, errNoCamera)
	}
	c := &capture{id: h.newID(), box: box, state: stateWaiting}
	h.captures[c.id] = c
	h.toKnobs(c.message())
	shoot := encode(map[string]any{"type": "capture", "id": c.id})
	for camera := range h.cameras {
		camera.send(shoot)
	}
	c.timer = time.AfterFunc(h.photoTimeout, func() { h.fail(c, stateWaiting, errNoPhoto) })
	return c.message()
}

// fail ends a capture that is still in the given state.
func (h *Hub) fail(c *capture, state, reason string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.state != state {
		return false
	}
	h.failLocked(c, reason)
	return true
}

func (h *Hub) failLocked(c *capture, reason string) {
	if c.timer != nil {
		c.timer.Stop()
	}
	c.state, c.err = stateFailed, reason
	h.toKnobs(c.message())
	h.forgetLater(c)
}

// Get gives a capture's present message.
func (h *Hub) Get(id string) (map[string]any, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.captures[id]
	if c == nil {
		return nil, false
	}
	return c.message(), true
}

// Waiting says whether a capture is waiting for its photo, so that an
// upload nobody wants need not be read.
func (h *Hub) Waiting(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch c := h.captures[id]; {
	case c == nil:
		return errNotFound
	case c.state != stateWaiting:
		return errWrongState
	}
	return nil
}

// Photo hands in the photo a capture is waiting for. Only the first one
// counts. Naming it goes on after this returns.
func (h *Hub) Photo(id string, jpeg []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.captures[id]
	switch {
	case c == nil:
		return errNotFound
	case c.state != stateWaiting:
		return errWrongState
	}
	c.timer.Stop()
	c.state = stateProcessing
	h.toKnobs(c.message())
	go h.process(c, jpeg)
	return nil
}

// process stores the photo, has it named and stores the item.
func (h *Hub) process(c *capture, jpeg []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), h.recognizeTimeout+20*time.Second)
	defer cancel()
	file, err := h.photos.Save(jpeg)
	if err != nil {
		h.logf("capture %s: saving the photo: %v", c.id, err)
		h.fail(c, stateProcessing, errNotSaved)
		return
	}
	number, err := h.store.ReserveItemID(ctx)
	if err != nil {
		h.logf("capture %s: %v", c.id, err)
		h.photos.Delete(file)
		h.fail(c, stateProcessing, errNotSaved)
		return
	}
	recognizeCtx, cancelRecognize := context.WithTimeout(ctx, h.recognizeTimeout)
	recognition, err := h.recognizer.Recognize(recognizeCtx, jpeg, number)
	cancelRecognize()
	recognition = tidy(recognition)
	if err == nil && recognition.ShortName == "" {
		err = errors.New("no name")
	}
	if err != nil {
		h.logf("capture %s: not recognised: %v", c.id, err)
		h.photos.Delete(file)
		h.fail(c, stateProcessing, errNotRecognised)
		return
	}
	// A knob may have given the capture up while the model was looking.
	h.mu.Lock()
	gone := c.state != stateProcessing
	h.mu.Unlock()
	if gone {
		h.photos.Delete(file)
		return
	}
	item, err := h.store.AddItem(ctx, Item{
		ID: number, Box: c.box, File: file,
		ShortName: recognition.ShortName, Detail: recognition.Detail, Description: recognition.Description,
		Tags: recognition.Tags, Alternatives: recognition.Alternatives,
	})
	if err != nil {
		h.logf("capture %s: storing the item: %v", c.id, err)
		h.photos.Delete(file)
		h.fail(c, stateProcessing, errNotSaved)
		return
	}
	h.mu.Lock()
	if c.state != stateProcessing { // given up at the last moment
		h.mu.Unlock()
		h.remove(item.ID)
		return
	}
	c.state, c.item = stateDone, item
	h.toKnobs(c.message())
	c.timer = time.AfterFunc(h.acceptTimeout, func() { _ = h.Accept(c.id, 0) })
	h.mu.Unlock()
	h.BoxesChanged()
}

// settle marks a done capture as decided, once.
func (h *Hub) settle(id string) (*capture, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.captures[id]
	switch {
	case c == nil:
		return nil, errNotFound
	case c.state != stateDone || c.settled:
		return nil, errWrongState
	}
	c.settled = true
	c.timer.Stop()
	h.forgetLater(c)
	return c, nil
}

// Accept keeps a done capture's item: choice 0 as first named, choice n
// under the name of alternative n.
func (h *Hub) Accept(id string, choice int) error {
	c, err := h.settle(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Somebody may have deleted the item on the web page already.
	if err := h.store.AcceptItem(ctx, c.item.ID, choice); err != nil && !errors.Is(err, errNotFound) {
		h.logf("capture %s: keeping item %d: %v", id, c.item.ID, err)
		return err
	}
	return nil
}

// Discard throws a capture away: a done one's item and photo are deleted,
// one still under way ends as failed.
func (h *Hub) Discard(id string) error {
	h.mu.Lock()
	if c := h.captures[id]; c != nil && (c.state == stateWaiting || c.state == stateProcessing) {
		h.failLocked(c, errDiscarded)
		h.mu.Unlock()
		return nil
	}
	h.mu.Unlock()
	c, err := h.settle(id)
	if err != nil {
		return err
	}
	h.remove(c.item.ID)
	return nil
}

// remove deletes an item and its photo and tells the knobs the new counts.
func (h *Hub) remove(item int) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	file, err := h.store.DeleteItem(ctx, item)
	if err != nil && !errors.Is(err, errNotFound) {
		h.logf("deleting item %d: %v", item, err)
		return
	}
	h.photos.Delete(file)
	h.BoxesChanged()
}
