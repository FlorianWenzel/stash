package main

// The tools an agent gets for the inventory: an MCP server over HTTP,
// written out by hand. It keeps no sessions; every request stands for itself.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const about = "Stash is the user's home inventory: things (electronics parts, tools, cables, household items) lie in numbered " +
	"storage boxes, and stash remembers which box each thing was put into, with a photo and a description. " +
	"Use find_item when the user asks where something is or whether they have something. " +
	"Stash knows where a thing was last stored, not where it is now: say \"last stored in box 12\", not \"it is in box 12\"."

// The MCP versions this server can speak, newest first.
var mcpVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

type tool struct {
	Name        string         `json:"name"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations,omitempty"`
}

type props = map[string]any

func inputSchema(required []string, properties props) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

var (
	itemProp = props{"type": "integer", "minimum": 1, "description": "The item's id, as find_item or list_box gave it"}
	boxProp  = props{"type": "integer", "minimum": 1, "maximum": maxBoxNumber, "description": "The number written on the box"}
	readOnly = map[string]any{"readOnlyHint": true}
)

var tools = []tool{
	{
		Name: "find_item", Title: "Find an item",
		Description: "Searches the user's home inventory and says in which numbered box each matching item was last stored. " +
			`Use it for questions like "where are my heat shrink tubes?", "do I have an HDMI cable?" or "which box has the M3 screws?". ` +
			"The query is a few words naming the thing, in English or German; partial words and small typing errors are tolerated, and items carry " +
			"synonyms as tags. If nothing fits, try again with a synonym, the other language or a broader word (\"relay\" → \"relais\" → \"switch\") " +
			"before telling the user it is not there. An empty query lists the most recently stored items. " +
			"Each match has the item's id (needed by move_item, remove_item and correct_item), its name, detail and description, the box number and name, " +
			"the date it was stored and the address of its photo. Matches are ordered best first; the later ones may be unrelated, " +
			"so judge by name and description. Report a location as where the item was last stored, not as a certainty.",
		InputSchema: inputSchema([]string{"query"}, props{
			"query": props{"type": "string", "maxLength": 200, "description": `What to look for, e.g. "heat shrink" or "schrumpfschlauch"; empty for the newest items`},
			"limit": props{"type": "integer", "minimum": 1, "maximum": 50, "description": "How many matches at most (default 8)"},
		}),
		Annotations: readOnly,
	},
	{
		Name: "list_boxes", Title: "List the boxes",
		Description: "Lists all storage boxes of the user's inventory: the number written on each, its name if it has one, and how many items it holds. " +
			"Also says which boxes were used most recently. Use it for an overview, or to find the box a name like \"the cable box\" refers to.",
		InputSchema: inputSchema(nil, props{}),
		Annotations: readOnly,
	},
	{
		Name: "list_box", Title: "List one box",
		Description: `Lists everything last stored in one box, newest first, with each item's id, name, detail and date. Use it for "what is in box 7?" ` +
			"or to find an item's id when the user points at a box.",
		InputSchema: inputSchema([]string{"box"}, props{"box": boxProp}),
		Annotations: readOnly,
	},
	{
		Name: "move_item", Title: "Move an item to another box",
		Description: `Records that an item now lies in another box, e.g. after "I put the multimeter into box 3". Find the item's id with find_item first. ` +
			"A box number not used before becomes a new box. This only updates the record; the user moves the thing.",
		InputSchema: inputSchema([]string{"item", "box"}, props{"item": itemProp, "box": boxProp}),
	},
	{
		Name: "remove_item", Title: "Remove an item",
		Description: `Deletes an item and its photo from the inventory, for things that are used up, given away, broken or thrown out ("I used up the relays", ` +
			`"I sold the old router"). Find the item's id with find_item first and, if several items match, ask which one is meant. This cannot be undone.`,
		InputSchema: inputSchema([]string{"item"}, props{"item": itemProp}),
		Annotations: map[string]any{"destructiveHint": true},
	},
	{
		Name: "correct_item", Title: "Correct an item",
		Description: "Changes what the inventory says about an item, when the vision model named it wrongly or the user tells you more about it " +
			`("those are 5 V relays, not 12 V", "there are only three left"). Give only the fields to change. ` +
			"Good tags make the item findable later: lower-case words in English and German, synonyms included.",
		InputSchema: inputSchema([]string{"item"}, props{
			"item":        itemProp,
			"short_name":  props{"type": "string", "minLength": 1, "maxLength": maxShortName, "description": `What it is, e.g. "USB-C Breakout"; it must fit a very small display`},
			"detail":      props{"type": "string", "maxLength": maxDetail, "description": `Quantity or the key value, e.g. "4x" or "5 V · 10 A"`},
			"description": props{"type": "string", "maxLength": maxDescription, "description": "One or two sentences on what it is and what it is for"},
			"tags":        props{"type": "array", "maxItems": maxTags, "items": props{"type": "string", "maxLength": maxTagLength}, "description": "All search words for the item; they replace the present ones"},
		}),
	},
	{
		Name: "rename_box", Title: "Name a box",
		Description: `Gives a box a name that says what kind of things go into it, e.g. "Cables" or "Electronics misc". The name is shown on the station's ` +
			"small display next to the box number. An empty name takes the name away.",
		InputSchema: inputSchema([]string{"box", "name"}, props{
			"box":  boxProp,
			"name": props{"type": "string", "maxLength": maxBoxName, "description": "The new name, at most 24 characters"},
		}),
	},
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []content `json:"content"`
	IsError bool      `json:"isError,omitempty"`
}

// serveMCP answers one POST to /mcp.
func (s *server) serveMCP(w http.ResponseWriter, r *http.Request, body []byte) {
	trimmed := strings.TrimSpace(string(body))
	var requests []rpcRequest
	batch := strings.HasPrefix(trimmed, "[")
	var err error
	if batch {
		err = json.Unmarshal(body, &requests)
	} else {
		var one rpcRequest
		err = json.Unmarshal(body, &one)
		requests = []rpcRequest{one}
	}
	if err != nil || len(requests) == 0 {
		writeJSON(w, http.StatusBadRequest, rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "Parse error"}})
		return
	}
	var responses []rpcResponse
	for _, request := range requests {
		// What carries no id wants no answer.
		if len(request.ID) == 0 || string(request.ID) == "null" {
			continue
		}
		response := rpcResponse{JSONRPC: "2.0", ID: request.ID}
		if request.JSONRPC != "2.0" || request.Method == "" {
			response.Error = &rpcError{-32600, "Invalid request"}
		} else {
			response.Result, response.Error = s.handleMCP(r.Context(), s.baseURL(r), request)
		}
		responses = append(responses, response)
	}
	switch {
	case len(responses) == 0:
		w.WriteHeader(http.StatusAccepted)
	case batch:
		writeJSON(w, http.StatusOK, responses)
	default:
		writeJSON(w, http.StatusOK, responses[0])
	}
}

func (s *server) handleMCP(ctx context.Context, base string, request rpcRequest) (any, *rpcError) {
	switch request.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(request.Params, &params)
		version := mcpVersions[0]
		for _, known := range mcpVersions {
			if known == params.ProtocolVersion {
				version = known
			}
		}
		return map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "stash", "title": "Stash", "version": version0},
			"instructions":    about,
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(request.Params, &params); err != nil {
			return nil, &rpcError{-32602, "Invalid params"}
		}
		for _, t := range tools {
			if t.Name == params.Name {
				return s.callTool(ctx, base, t.Name, params.Arguments), nil
			}
		}
		return nil, &rpcError{-32602, "Unknown tool: " + params.Name}
	}
	return nil, &rpcError{-32601, "Method not found: " + request.Method}
}

// day writes a date the way people say it to each other.
func day(t time.Time) string { return t.Local().Format("2006-01-02") }

// boxLabel is "box 12 (Electronics misc)", or "box 12" for one without a name.
func boxLabel(id int, name string) string {
	if name == "" {
		return fmt.Sprintf("box %d", id)
	}
	return fmt.Sprintf("box %d (%s)", id, name)
}

// foundItem is an item as an agent is told about it.
type foundItem struct {
	ID          int      `json:"id"`
	ShortName   string   `json:"short_name"`
	Detail      string   `json:"detail"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Box         int      `json:"box"`
	BoxName     string   `json:"box_name"`
	StoredAt    string   `json:"stored_at"`
	Location    string   `json:"location"`
	PhotoURL    string   `json:"photo_url,omitempty"`
}

func found(item Item, boxName, base string, full bool) foundItem {
	f := foundItem{
		ID: item.ID, ShortName: item.ShortName, Detail: item.Detail, Box: item.Box, BoxName: boxName,
		StoredAt: day(item.StoredAt),
		Location: "last stored in " + boxLabel(item.Box, boxName) + " on " + day(item.StoredAt),
	}
	if full {
		f.Description, f.Tags = item.Description, item.Tags
	}
	if item.Photo != "" {
		f.PhotoURL = base + item.Photo
	}
	return f
}

func (s *server) callTool(ctx context.Context, base, name string, arguments json.RawMessage) toolResult {
	say := func(text string) toolResult { return toolResult{Content: []content{{Type: "text", Text: text}}} }
	sayJSON := func(value any) toolResult {
		data, _ := json.MarshalIndent(value, "", " ")
		return say(string(data))
	}
	failed := func(what string, err error) toolResult {
		var input inputError
		text := what + ": "
		switch {
		case errors.Is(err, errNotFound):
			text += "there is no such item or box. Look the id up again with find_item or list_boxes."
		case errors.As(err, &input):
			text += input.Error()
		default:
			s.logf("tool %s: %v", name, err)
			text += "something went wrong on the server."
		}
		return toolResult{Content: []content{{Type: "text", Text: text}}, IsError: true}
	}
	// "box" here is the tool's own argument; it hides the patch's, which
	// only move_item sets.
	var args struct {
		Query string  `json:"query"`
		Limit int     `json:"limit"`
		Item  int     `json:"item"`
		Box   int     `json:"box"`
		Name  *string `json:"name"`
		ItemPatch
	}
	if len(arguments) > 0 {
		if err := json.Unmarshal(arguments, &args); err != nil {
			return failed("The arguments do not fit the tool", inputError(err.Error()))
		}
	}
	boxNames := func() (map[int]string, error) {
		boxes, _, err := s.store.Boxes(ctx)
		names := map[int]string{}
		for _, box := range boxes {
			names[box.ID] = box.Name
		}
		return names, err
	}
	switch name {
	case "find_item":
		limit := 8
		if args.Limit > 0 {
			limit = min(args.Limit, 50)
		}
		items, err := s.store.Search(ctx, args.Query, limit)
		if err != nil {
			return failed("Not searched", err)
		}
		names, err := boxNames()
		if err != nil {
			return failed("Not searched", err)
		}
		if len(items) == 0 {
			if strings.TrimSpace(args.Query) == "" {
				return say("The inventory is empty.")
			}
			return say(fmt.Sprintf("Nothing in the inventory matches %q. Try a synonym, the German or English word, or a broader term before concluding it is not there.", args.Query))
		}
		matches := make([]foundItem, len(items))
		for i, item := range items {
			matches[i] = found(item, names[item.Box], base, true)
		}
		return sayJSON(map[string]any{
			"matches": matches,
			"note":    "Best match first; later ones may be unrelated. Locations are where each item was last stored.",
		})
	case "list_boxes":
		boxes, recent, err := s.store.Boxes(ctx)
		if err != nil {
			return failed("Not listed", err)
		}
		return sayJSON(map[string]any{"boxes": boxList("", boxes, recent)["boxes"], "recently_used": boxList("", boxes, recent)["recent"]})
	case "list_box":
		box, items, err := s.store.Box(ctx, args.Box)
		if err != nil {
			return failed("Not listed", err)
		}
		listed := make([]foundItem, len(items))
		for i, item := range items {
			listed[i] = found(item, box.Name, base, false)
		}
		return sayJSON(map[string]any{"box": box.ID, "name": box.Name, "count": box.Count, "items": listed})
	case "move_item":
		if !validBox(args.Box) {
			return failed("Not moved", inputError("box must be the number of a box"))
		}
		item, err := s.updateItem(ctx, args.Item, ItemPatch{Box: &args.Box})
		if err != nil {
			return failed("Not moved", err)
		}
		names, _ := boxNames()
		return say(fmt.Sprintf("Recorded: item %d (%s) is now in %s.", item.ID, item.ShortName, boxLabel(item.Box, names[item.Box])))
	case "remove_item":
		item, err := s.deleteItem(ctx, args.Item)
		if err != nil {
			return failed("Not removed", err)
		}
		return say(fmt.Sprintf("Removed item %d (%s), which was last stored in box %d, and its photo.", item.ID, item.ShortName, item.Box))
	case "correct_item":
		patch := args.ItemPatch
		patch.Box = nil // moving is move_item's business
		if patch.ShortName == nil && patch.Detail == nil && patch.Description == nil && patch.Tags == nil {
			return failed("Nothing changed", inputError("give at least one of short_name, detail, description, tags"))
		}
		item, err := s.updateItem(ctx, args.Item, patch)
		if err != nil {
			return failed("Not changed", err)
		}
		names, _ := boxNames()
		return sayJSON(map[string]any{"changed": found(item, names[item.Box], base, true)})
	case "rename_box":
		if args.Name == nil {
			return failed("Not renamed", inputError("name is required"))
		}
		box, err := s.renameBox(ctx, args.Box, *args.Name)
		if err != nil {
			return failed("Not renamed", err)
		}
		if box.Name == "" {
			return say(fmt.Sprintf("Box %d has no name any more.", box.ID))
		}
		return say(fmt.Sprintf("Box %d is now called %q.", box.ID, box.Name))
	}
	return failed("Not done", inputError("unknown tool"))
}
