package main

// Tests against a real Postgres. They run when STASH_TEST_DATABASE_URL
// names one, e.g.
//
//	docker run -d --name stash-dev-pg -e POSTGRES_USER=stash -e POSTGRES_PASSWORD=stash \
//	  -e POSTGRES_DB=stash -p 127.0.0.1:54329:5432 postgres:17
//	STASH_TEST_DATABASE_URL=postgres://stash:stash@127.0.0.1:54329/stash go test -race ./...
//
// Each test works in a schema of its own and removes it afterwards.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func testStore(t *testing.T) *pgStore {
	t.Helper()
	base := os.Getenv("STASH_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("STASH_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	var random [6]byte
	_, _ = rand.Read(random[:])
	schemaName := "test_" + hex.EncodeToString(random[:])
	address, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	query := address.Query()
	query.Set("search_path", schemaName+",public")
	address.RawQuery = query.Encode()

	admin, err := openStore(ctx, base, 10*time.Second)
	if err != nil {
		t.Fatalf("connecting to %s: %v", address.Redacted(), err)
	}
	if _, err := admin.pool.Exec(ctx, `CREATE SCHEMA `+schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.pool.Exec(ctx, `DROP SCHEMA `+schemaName+` CASCADE`)
		admin.Close()
	})
	store, err := openStore(ctx, address.String(), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

// put stores an item and gives its number.
func put(t *testing.T, store Store, item Item) int {
	t.Helper()
	ctx := context.Background()
	id, err := store.ReserveItemID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	item.ID = id
	if _, err := store.AddItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSchemaCanBeAppliedAgain(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	put(t, store, Item{Box: 1, ShortName: "Thing"})
	for range 2 {
		if err := migrate(ctx, store.pool); err != nil {
			t.Fatal(err)
		}
	}
	if item, err := store.Item(ctx, 1); err != nil || item.ShortName != "Thing" {
		t.Errorf("after migrating again: %+v, %v", item, err)
	}
}

func TestBoxes(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	if boxes, recent, err := store.Boxes(ctx); err != nil || len(boxes) != 0 || len(recent) != 0 {
		t.Errorf("at first: %v %v %v", boxes, recent, err)
	}
	if next, _ := store.NextBoxID(ctx); next != 1 {
		t.Errorf("the first box would be %d", next)
	}
	if created, err := store.EnsureBox(ctx, 7); !created || err != nil {
		t.Errorf("EnsureBox: %v %v", created, err)
	}
	if created, err := store.EnsureBox(ctx, 7); created || err != nil {
		t.Errorf("EnsureBox again: %v %v", created, err)
	}
	if next, _ := store.NextBoxID(ctx); next != 8 {
		t.Errorf("the next box would be %d", next)
	}
	// Many new boxes at once get numbers of their own.
	var all sync.WaitGroup
	numbers := make([]int, 8)
	for i := range numbers {
		all.Go(func() {
			var err error
			if numbers[i], err = store.NewBox(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	slices.Sort(numbers)
	if !reflect.DeepEqual(numbers, []int{8, 9, 10, 11, 12, 13, 14, 15}) {
		t.Errorf("new boxes: %v", numbers)
	}

	// Empty boxes were never used; used ones are listed newest first, five at most.
	for _, box := range []int{9, 7, 30, 11, 9, 12, 13} {
		put(t, store, Item{Box: box, ShortName: fmt.Sprintf("Thing for %d", box)})
	}
	boxes, recent, err := store.Boxes(ctx)
	if err != nil || len(boxes) != 10 || boxes[0] != (Box{ID: 7, Count: 1}) || boxes[2] != (Box{ID: 9, Count: 2}) || boxes[9] != (Box{ID: 30, Count: 1}) {
		t.Errorf("boxes: %v, %v", boxes, err)
	}
	if !reflect.DeepEqual(recent, []int{13, 12, 9, 11, 30}) {
		t.Errorf("recent: %v", recent)
	}

	if box, err := store.RenameBox(ctx, 9, "Kabel & Stecker"); err != nil || box != (Box{ID: 9, Name: "Kabel & Stecker", Count: 2}) {
		t.Errorf("rename: %+v, %v", box, err)
	}
	if _, err := store.RenameBox(ctx, 99, "x"); err != errNotFound {
		t.Errorf("renaming no box: %v", err)
	}
	box, items, err := store.Box(ctx, 9)
	if err != nil || box.Name != "Kabel & Stecker" || box.Count != 2 || len(items) != 2 || items[0].ID < items[1].ID {
		t.Errorf("box 9: %+v %+v %v", box, items, err)
	}
	if _, _, err := store.Box(ctx, 99); err != errNotFound {
		t.Errorf("no box: %v", err)
	}
}

func TestItems(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	alternatives := []Alternative{{ShortName: "USB-C PD Trigger", Detail: "4x"}, {ShortName: "USB-C Socket"}}
	id := put(t, store, Item{Box: 12, ShortName: "USB-C Breakout", Detail: "4x · 5V", Description: "Boards.", Tags: []string{"usb", "platine"}, File: "abc.jpg", Alternatives: alternatives})
	item, err := store.Item(ctx, id)
	if err != nil || item.Box != 12 || item.ShortName != "USB-C Breakout" || item.Detail != "4x · 5V" || item.Description != "Boards." ||
		!reflect.DeepEqual(item.Tags, []string{"usb", "platine"}) || item.File != "abc.jpg" || item.Photo != "/photos/abc.jpg" ||
		!reflect.DeepEqual(item.Alternatives, alternatives) || item.Accepted || time.Since(item.StoredAt) > time.Minute {
		t.Errorf("stored: %+v, %v", item, err)
	}
	// An item without tags or photo has an empty list and no address.
	bare := put(t, store, Item{Box: 12, ShortName: "Bare"})
	if item, _ := store.Item(ctx, bare); item.Tags == nil || len(item.Tags) != 0 || item.Photo != "" || len(item.Alternatives) != 0 {
		t.Errorf("bare: %+v", item)
	}

	// Accepting: as it is, by alternative, and with a choice there is none for.
	for choice, want := range map[int]string{0: "USB-C Breakout", 1: "USB-C PD Trigger", 2: "USB-C Socket", 3: "USB-C Breakout", -1: "USB-C Breakout"} {
		id := put(t, store, Item{Box: 1, ShortName: "USB-C Breakout", Detail: "4x · 5V", Alternatives: alternatives})
		if err := store.AcceptItem(ctx, id, choice); err != nil {
			t.Fatal(err)
		}
		item, _ := store.Item(ctx, id)
		wantDetail := map[string]string{"USB-C Breakout": "4x · 5V", "USB-C PD Trigger": "4x", "USB-C Socket": ""}[want]
		if !item.Accepted || item.ShortName != want || item.Detail != wantDetail {
			t.Errorf("choice %d: %+v", choice, item)
		}
	}
	if err := store.AcceptItem(ctx, 9999, 0); err != errNotFound {
		t.Errorf("accepting no item: %v", err)
	}
	if err := store.AcceptAll(ctx); err != nil {
		t.Fatal(err)
	}
	if item, _ := store.Item(ctx, id); !item.Accepted {
		t.Error("AcceptAll left one out")
	}

	// Changing fields leaves the others and the date alone.
	name, tags := "USB-C Board", []string{"usb-c"}
	changed, err := store.UpdateItem(ctx, id, ItemPatch{ShortName: &name, Tags: &tags})
	if err != nil || changed.ShortName != name || changed.Detail != "4x · 5V" || !reflect.DeepEqual(changed.Tags, tags) || !changed.StoredAt.Equal(item.StoredAt) || changed.Box != 12 {
		t.Errorf("changed: %+v, %v", changed, err)
	}
	// Moving makes the box if need be, marks it as used and renews the date.
	target := 40
	moved, err := store.UpdateItem(ctx, id, ItemPatch{Box: &target})
	if err != nil || moved.Box != 40 || !moved.StoredAt.After(item.StoredAt) {
		t.Errorf("moved: %+v, %v", moved, err)
	}
	if _, recent, _ := store.Boxes(ctx); recent[0] != 40 {
		t.Errorf("recent after the move: %v", recent)
	}
	// "Moving" it to where it is changes nothing.
	put(t, store, Item{Box: 2, ShortName: "Later"})
	again, _ := store.UpdateItem(ctx, id, ItemPatch{Box: &target})
	if _, recent, _ := store.Boxes(ctx); recent[0] != 2 || !again.StoredAt.Equal(moved.StoredAt) {
		t.Errorf("after moving to the same box: recent %v", recent)
	}
	if _, err := store.UpdateItem(ctx, 9999, ItemPatch{Box: &target}); err != errNotFound {
		t.Errorf("changing no item: %v", err)
	}
	other := 77
	if _, err := store.UpdateItem(ctx, 9999, ItemPatch{Box: &other}); err != errNotFound {
		t.Errorf("moving no item: %v", err)
	}
	if _, _, err := store.Box(ctx, 77); err != errNotFound {
		t.Error("moving no item made a box")
	}

	if file, err := store.DeleteItem(ctx, id); err != nil || file != "abc.jpg" {
		t.Errorf("delete: %q, %v", file, err)
	}
	if _, err := store.DeleteItem(ctx, id); err != errNotFound {
		t.Errorf("deleting twice: %v", err)
	}
	if _, err := store.Item(ctx, id); err != errNotFound {
		t.Errorf("after delete: %v", err)
	}
}

func TestSearchRanking(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	things := map[string]int{}
	for _, item := range []Item{
		{Box: 12, ShortName: "Heat Shrink Tubes", Detail: "assorted", Description: "Assortment of heat shrink tubing in several diameters.",
			Tags: []string{"heat shrink", "tubing", "schrumpfschlauch", "isolierung", "insulation", "kabel"}},
		{Box: 12, ShortName: "USB-C Breakout", Detail: "4x · 5V", Description: "Breakout boards for USB-C sockets with pin headers.",
			Tags: []string{"usb", "usb-c", "breakout", "platine", "adapter"}},
		{Box: 3, ShortName: "Relay Module", Detail: "2x · 5 V", Description: "Two-channel relay boards with optocouplers.",
			Tags: []string{"relay", "relais", "schalter", "switch"}},
		{Box: 5, ShortName: "USB-C Cable", Detail: "2 m", Description: "Braided charging cable; fits the breakout boards too.",
			Tags: []string{"usb", "kabel", "cable", "ladekabel", "charging"}},
		{Box: 5, ShortName: "Soldering Iron Tips", Detail: "3x", Description: "Replacement tips. Keep them away from heat shrink and cable ties.",
			Tags: []string{"lötspitze", "löten", "soldering", "lötkolben"}},
		{Box: 8, ShortName: "M3 Screws", Detail: "50x · 12 mm", Description: "Machine screws with a hex socket.",
			Tags: []string{"schrauben", "screws", "m3", "inbus", "bolts"}},
	} {
		things[item.ShortName] = put(t, store, item)
	}
	search := func(query string) []string {
		t.Helper()
		items, err := store.Search(ctx, query, 10)
		if err != nil {
			t.Fatalf("search %q: %v", query, err)
		}
		names := []string{}
		for _, item := range items {
			names = append(names, item.ShortName)
		}
		return names
	}

	// The first match must be this one.
	for query, want := range map[string]string{
		"heat shrink tubes":        "Heat Shrink Tubes", // though the soldering tips mention heat shrink
		"where are my heat shrink": "Heat Shrink Tubes", // words that are nowhere do no harm
		"Schrumpfschlauch":         "Heat Shrink Tubes", // German, from the tags
		"schrumpf":                 "Heat Shrink Tubes", // the beginning of a word
		"schlauch":                 "Heat Shrink Tubes", // the end of one
		"shrink tubing":            "Heat Shrink Tubes",
		"relais":                   "Relay Module",
		"relays":                   "Relay Module", // a plural that is nowhere
		"relay":                    "Relay Module",
		"breakot":                  "USB-C Breakout", // typing errors
		"Schruaben":                "M3 Screws",
		"srews m3":                 "M3 Screws",
		"usb cable":                "USB-C Cable",
		"usb breakout":             "USB-C Breakout",
		"USB-C Kabel":              "USB-C Cable",
		"ladekabel":                "USB-C Cable",
		"LÖTSPITZE":                "Soldering Iron Tips",
		"löt":                      "Soldering Iron Tips",
		"12 mm":                    "M3 Screws",    // from the detail
		"optocoupler":              "Relay Module", // from the description
	} {
		if got := search(query); len(got) == 0 || got[0] != want {
			t.Errorf("search %q: %q, want %q first", query, got, want)
		}
	}
	// A word in the name counts for more than the same word in a description.
	if got := search("cable"); len(got) < 2 || got[0] != "USB-C Cable" || !slices.Contains(got, "Soldering Iron Tips") {
		t.Errorf(`search "cable": %q`, got)
	}
	// Both USB things, and nothing that is not one.
	if got := search("usb"); len(got) != 2 || !slices.Contains(got, "USB-C Cable") || !slices.Contains(got, "USB-C Breakout") {
		t.Errorf(`search "usb": %q`, got)
	}
	if got := search("kabel"); !slices.Contains(got, "USB-C Cable") || !slices.Contains(got, "Heat Shrink Tubes") {
		t.Errorf(`search "kabel": %q`, got)
	}
	for _, query := range []string{"unicorn", "zzz", "?!", "x"} {
		if got := search(query); len(got) != 0 {
			t.Errorf("search %q: %q, want nothing", query, got)
		}
	}
	// What a query is made of cannot break it.
	for _, query := range []string{`'; DROP TABLE items; --`, `a:* & !b | (c`, `\`, strings.Repeat("usb ", 500), "💾"} {
		if _, err := store.Search(ctx, query, 10); err != nil {
			t.Errorf("search %q: %v", query, err)
		}
	}

	// Without words: the newest first, as many as asked for.
	if got := search(""); len(got) != 6 || got[0] != "M3 Screws" || got[5] != "Heat Shrink Tubes" {
		t.Errorf("the newest: %q", got)
	}
	if items, _ := store.Search(ctx, "  ", 2); len(items) != 2 {
		t.Errorf("the newest two: %d", len(items))
	}
	if items, _ := store.Search(ctx, "usb", 1); len(items) != 1 {
		t.Errorf("limit: %d", len(items))
	}

	// Search follows changes.
	name, tags := "Zener Diodes", []string{"zenerdiode", "z-diode"}
	if _, err := store.UpdateItem(ctx, things["M3 Screws"], ItemPatch{ShortName: &name, Tags: &tags}); err != nil {
		t.Fatal(err)
	}
	if got := search("zener"); len(got) != 1 || got[0] != "Zener Diodes" {
		t.Errorf("after renaming: %q", got)
	}
	if got := search("schrauben"); len(got) != 0 {
		t.Errorf("the old tags still find it: %q", got)
	}
}

// The whole way once more, with the real store underneath: tap, photo,
// name, accept, and then found by search and by an agent.
func TestStationOnPostgres(t *testing.T) {
	store := testStore(t)
	s := newStation(t, store, nil)
	knob := s.knob()
	s.camera()
	id, item := s.capturedItem(knob, `"new"`)
	if boxes := knob.nextOf("boxes"); !reflect.DeepEqual(boxes["recent"], []any{1.0}) {
		t.Errorf("boxes after done: %v", boxes)
	}
	knob.say(fmt.Sprintf(`{"type":"accept","id":%q,"choice":1}`, id))
	eventually(t, "accepted", func() bool {
		stored, _ := store.Item(context.Background(), item)
		return stored.Accepted && stored.ShortName == "USB-C PD Trigger"
	})
	status, body := s.call("GET", "/api/search?q=usb+trigger", nil)
	if items := body["items"].([]any); status != 200 || len(items) != 1 || items[0].(map[string]any)["short_name"] != "USB-C PD Trigger" {
		t.Errorf("search: %d %v", status, body)
	}
	text, isError := s.tool("find_item", map[string]any{"query": "platine"}, nil)
	if isError || !strings.Contains(text, "USB-C PD Trigger") || !strings.Contains(text, "last stored in box 1 on") || !strings.Contains(text, "/photos/") {
		t.Errorf("find_item: %s", text)
	}
	text, _ = s.tool("rename_box", map[string]any{"box": 1, "name": "Electronics"}, nil)
	if boxes := knob.nextOf("boxes"); boxes["boxes"].([]any)[0].(map[string]any)["name"] != "Electronics" {
		t.Errorf("rename_box: %s, then %v", text, boxes)
	}
	// A second one, thrown away again.
	id, item = s.capturedItem(knob, "1")
	knob.say(fmt.Sprintf(`{"type":"discard","id":%q}`, id))
	eventually(t, "discarded", func() bool {
		_, err := store.Item(context.Background(), item)
		return err == errNotFound && s.photoFiles() == 1
	})
}
