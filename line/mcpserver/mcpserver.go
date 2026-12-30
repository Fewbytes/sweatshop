// Package mcpserver exposes the line's station API as an MCP server over
// stdio. Tools only call the station API with the caller's own token, so
// authorization stays at the station.
package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/Fewbytes/sweatshop/line/linestore"
	"github.com/Fewbytes/sweatshop/line/station"
)

const protocolVersion = "2024-11-05"

// serverName and serverVersion fill initialize's serverInfo. MCP clients such
// as Claude Code reject a server whose serverInfo lacks a string version. The
// sweatshop binary has no stamped build version, so this is a constant; bump
// it when the tool set changes.
const (
	serverName    = "sweatshop-line"
	serverVersion = "0.1.0"
)

// maxMessageBytes bounds one JSON-RPC line; bufio's 64KB default would end
// the session on a large request.
const maxMessageBytes = 16 << 20

// JSON-RPC 2.0 error codes.
const (
	codeParseError     = -32700
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
)

// LineSource is the read-only station API behind the tools; station.Client
// implements it. It has no write method, so no tool can change the line.
type LineSource interface {
	Status(ctx context.Context) (station.Status, error)
	Events(ctx context.Context, since, card, station string) ([]linestore.Event, error)
	Logs(ctx context.Context, since, station string) ([]linestore.LogLine, error)
	ListReports(ctx context.Context, prefix string) ([]string, error)
	GetReport(ctx context.Context, key string) ([]byte, error)
	PresignReport(ctx context.Context, key string, ttl time.Duration) (station.PresignedReport, error)
}

// CardsSource is the station API behind the cards_* tools other than the label
// ones; station.Client implements it. The station decides which role may do
// what (for example only the viceroy offers) and the tools return its refusal
// verbatim.
type CardsSource interface {
	CardsList(ctx context.Context, f station.ListFilter) ([]byte, error)
	CardShow(ctx context.Context, id string) ([]byte, error)
	CardCreate(ctx context.Context, nc station.NewCard) ([]byte, error)
	CardComment(ctx context.Context, id, text string) ([]byte, error)
	CardClose(ctx context.Context, id, reason string) error
	CardOffer(ctx context.Context, id string) ([]byte, error)
	CardApprove(ctx context.Context, id string) error
	CardUpdate(ctx context.Context, id string, u station.CardUpdate) error
	CardReopen(ctx context.Context, id, reason string) error
	CardDepend(ctx context.Context, id, blocker string) error
}

// LabelSource is the station API write behind cards_label_add and
// cards_label_remove; station.Client implements it. The station enforces the
// label allowlist, so the tools do not.
type LabelSource interface {
	CardLabels(ctx context.Context, id string, change station.LabelChange) error
}

// SyncSource is the station API behind line_dolt_sync and line_sync_master;
// station.Client implements it. The station limits Dolt syncs to one a minute
// and the tools return that refusal verbatim.
type SyncSource interface {
	DoltSync(ctx context.Context) (station.DoltSyncResult, error)
	SyncMaster(ctx context.Context, repoDir string) (string, error)
}

// ConstitutionSource is the station API behind the constitution_* tools;
// station.Client implements it. Propose only posts the proposal to the
// channel for the king's approval and changes nothing by itself.
type ConstitutionSource interface {
	ConstitutionGet(ctx context.Context) ([]byte, error)
	ConstitutionLog(ctx context.Context) ([]station.ConstitutionEntry, error)
	ConstitutionPropose(ctx context.Context, toml []byte) (int, error)
}

// Server serves MCP requests, one JSON object per line, for one station
// client.
type Server struct {
	Line   LineSource
	Cards  CardsSource
	Labels LabelSource
	Sync   SyncSource

	Constitution ConstitutionSource
}

type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolInfo struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

const (
	toolLineStatus       = "line_status"
	toolLineEvents       = "line_events"
	toolLineLogs         = "line_logs"
	toolCardsList        = "cards_list"
	toolCardsShow        = "cards_show"
	toolCardsCreate      = "cards_create"
	toolCardsComment     = "cards_comment"
	toolCardsClose       = "cards_close"
	toolCardsOffer       = "cards_offer"
	toolCardsApprove     = "cards_approve"
	toolCardsUpdate      = "cards_update"
	toolCardsReopen      = "cards_reopen"
	toolCardsDepend      = "cards_depend"
	toolCardsLabelAdd    = "cards_label_add"
	toolCardsLabelRemove = "cards_label_remove"

	toolReportsList    = "reports_list"
	toolReportsGet     = "reports_get"
	toolReportsPresign = "reports_presign"
	toolLineDoltSync   = "line_dolt_sync"
	toolLineSyncMaster = "line_sync_master"

	toolConstitutionGet     = "constitution_get"
	toolConstitutionLog     = "constitution_log"
	toolConstitutionPropose = "constitution_propose"
)

func stringProperty(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func labelToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id":    stringProperty("card ID"),
			"label": stringProperty("label name"),
		},
		"required": []string{"id", "label"},
	}
}

func cardIDSchema(extra map[string]any, required ...string) map[string]any {
	props := map[string]any{"id": stringProperty("card ID")}
	for k, v := range extra {
		props[k] = v
	}
	return map[string]any{"type": "object", "properties": props, "required": append([]string{"id"}, required...)}
}

var toolList = []toolInfo{{
	Name:        toolLineStatus,
	Description: "Read-only snapshot of the line: master commit, stations, held cards, budgets and andon state.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
}, {
	Name:        toolLineEvents,
	Description: "Read-only line events, oldest first, optionally filtered.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{
		"since":   stringProperty("only events from the last duration, e.g. 36h or 7d; default all history"),
		"card":    stringProperty("only events of this card ID"),
		"station": stringProperty("only events by this station"),
	}},
}, {
	Name:        toolLineLogs,
	Description: "Read-only redacted logs of line components (viceroy token only).",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{
		"since":   stringProperty("only lines from the last duration, e.g. 36h or 7d; default all stored lines"),
		"station": stringProperty("only lines of this station (serve is the station API)"),
	}},
}, {
	Name:        toolCardsList,
	Description: "List cards as JSON. With ready set this is the backlog: open cards with no open blockers.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{
		"status": stringProperty("only cards in this status, e.g. open or in_progress"),
		"label":  stringProperty("only cards with this label"),
		"parent": stringProperty("only children of this card ID"),
		"ready":  map[string]any{"type": "boolean", "description": "only cards ready to work on"},
	}},
}, {
	Name:        toolCardsShow,
	Description: "Show one card as JSON: description, comments, dependencies and parent.",
	InputSchema: cardIDSchema(nil),
}, {
	Name:        toolCardsCreate,
	Description: "Create a card. Labels, blocks, blocked_by and approve are for the owner token only; the station refuses them otherwise and its refusal is returned verbatim.",
	InputSchema: map[string]any{"type": "object", "required": []string{"title", "type", "priority"}, "properties": map[string]any{
		"title":       stringProperty("card title"),
		"description": stringProperty("card description"),
		"type":        stringProperty("card type, e.g. task, bug or epic"),
		"priority":    map[string]any{"type": "integer", "description": "priority, 0 highest"},
		"parent":      stringProperty("parent card ID"),
		"acceptance":  stringProperty("acceptance criteria"),
		"labels":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "labels to set (owner only)"},
		"blocks":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "card IDs the new card blocks (owner only)"},
		"blocked_by":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "card IDs that block the new card (owner only)"},
		"approve":     map[string]any{"type": "boolean", "description": "put the new card on the line as the owner's approval (owner only)"},
	}},
}, {
	Name:        toolCardsComment,
	Description: "Add a comment to a card. The viceroy may comment on any card, other roles on their own; the station's refusal is returned verbatim.",
	InputSchema: cardIDSchema(map[string]any{"text": stringProperty("comment text")}, "text"),
}, {
	Name:        toolCardsClose,
	Description: "Close a card with a reason. A maker closes only a card its station holds, the owner any card; the station's refusal is returned verbatim.",
	InputSchema: cardIDSchema(map[string]any{"reason": stringProperty("why the card is closed")}),
}, {
	Name:        toolCardsOffer,
	Description: "Offer a card to the line or propose it (viceroy and owner; any other token gets the station's 403 verbatim).",
	InputSchema: cardIDSchema(nil),
}, {
	Name:        toolCardsApprove,
	Description: "Put a card on the line (owner only; any other token gets the station's 403 verbatim).",
	InputSchema: cardIDSchema(nil),
}, {
	Name:        toolCardsUpdate,
	Description: "Change a card's title and/or priority (owner only; any other token gets the station's 403 verbatim).",
	InputSchema: cardIDSchema(map[string]any{
		"title":    stringProperty("new title; omit to keep"),
		"priority": map[string]any{"type": "integer", "description": "new priority, 0 highest; omit to keep"},
	}),
}, {
	Name:        toolCardsReopen,
	Description: "Reopen a closed card, recording a reason (owner only; any other token gets the station's 403 verbatim).",
	InputSchema: cardIDSchema(map[string]any{"reason": stringProperty("why the card is reopened")}),
}, {
	Name:        toolCardsDepend,
	Description: "Make a card depend on a blocker card (owner only; any other token gets the station's 403 verbatim).",
	InputSchema: cardIDSchema(map[string]any{"blocker": stringProperty("ID of the card that blocks this one")}, "blocker"),
}, {
	Name:        toolCardsLabelAdd,
	Description: "Add a label to a card. The station refuses labels the caller may not set and its refusal is returned verbatim.",
	InputSchema: labelToolSchema(),
}, {
	Name:        toolCardsLabelRemove,
	Description: "Remove a label from a card. The station refuses labels the caller may not set and its refusal is returned verbatim.",
	InputSchema: labelToolSchema(),
}, {
	Name:        toolReportsList,
	Description: "Read-only keys of the reports bucket (kaizen, heijunka, gemba and CI reports) under a prefix (viceroy token only).",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{
		"prefix": stringProperty("only keys starting with this prefix; default all keys"),
	}},
}, {
	Name:        toolReportsGet,
	Description: "Read-only content of one report object by key (viceroy token only).",
	InputSchema: map[string]any{"type": "object", "required": []string{"key"}, "properties": map[string]any{
		"key": stringProperty("object key as returned by reports_list"),
	}},
}, {
	Name:        toolReportsPresign,
	Description: "Time-limited read-only link to a kaizen report; a ttl above the constitution's viceroy.presign_max_ttl is refused (viceroy token only).",
	InputSchema: map[string]any{"type": "object", "required": []string{"key"}, "properties": map[string]any{
		"key": stringProperty("kaizen report key as returned by reports_list"),
		"ttl": stringProperty("link lifetime, e.g. 15m; default the constitution's maximum"),
	}},
}, {
	Name:        toolLineDoltSync,
	Description: "Pull the card database from its Dolt upstream, then push the line's writes (viceroy only). The station allows one a minute; its refusal is returned verbatim.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
}, {
	Name:        toolLineSyncMaster,
	Description: "Refresh a clone to the line's current master (viceroy only). The clone's working tree is replaced, so it must not hold edits worth keeping.",
	InputSchema: map[string]any{
		"type":       "object",
		"properties": map[string]any{"repo": stringProperty("path of the clone to refresh")},
		"required":   []string{"repo"},
	},
}, {
	Name:        toolConstitutionGet,
	Description: "Read-only current constitution as TOML.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
}, {
	Name:        toolConstitutionLog,
	Description: "Read-only constitution history, newest first.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
}, {
	Name:        toolConstitutionPropose,
	Description: "Propose a full new constitution (viceroy only). Only posts the proposal to the channel for the king's approval; the live constitution does not change until the king approves.",
	InputSchema: map[string]any{
		"type":       "object",
		"properties": map[string]any{"toml": stringProperty("the complete proposed constitution TOML")},
		"required":   []string{"toml"},
	},
}}

// Serve answers requests from in until it closes. A malformed line gets a
// parse-error response so the client is never left waiting.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), maxMessageBytes)
	enc := json.NewEncoder(out)
	for scanner.Scan() {
		var req message
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			if err := enc.Encode(errorResponse(nil, codeParseError, err.Error())); err != nil {
				return err
			}
			continue
		}
		if len(req.ID) == 0 {
			continue // notification, e.g. notifications/initialized
		}
		if err := enc.Encode(s.handle(ctx, req)); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (s *Server) handle(ctx context.Context, req message) response {
	switch req.Method {
	case "initialize":
		return response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": serverName, "version": serverVersion},
		}}
	case "tools/list":
		return response{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": toolList}}
	case "tools/call":
		return s.call(ctx, req)
	default:
		return errorResponse(req.ID, codeMethodNotFound, "method not found: "+req.Method)
	}
}

func (s *Server) call(ctx context.Context, req message) response {
	var params struct {
		Name      string `json:"name"`
		Arguments struct {
			Since   string `json:"since"`
			Card    string `json:"card"`
			Station string `json:"station"`
			ID      string `json:"id"`
			Label   string `json:"label"`
			Prefix  string `json:"prefix"`
			Key     string `json:"key"`
			TTL     string `json:"ttl"`
			Repo    string `json:"repo"`
			TOML    string `json:"toml"`

			Status      string   `json:"status"`
			Parent      string   `json:"parent"`
			Ready       bool     `json:"ready"`
			Text        string   `json:"text"`
			Reason      string   `json:"reason"`
			Title       string   `json:"title"`
			Description string   `json:"description"`
			Type        string   `json:"type"`
			Priority    *int     `json:"priority"`
			Blocker     string   `json:"blocker"`
			Acceptance  string   `json:"acceptance"`
			Labels      []string `json:"labels"`
			Blocks      []string `json:"blocks"`
			BlockedBy   []string `json:"blocked_by"`
			Approve     bool     `json:"approve"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return errorResponse(req.ID, codeInvalidParams, err.Error())
	}
	args := params.Arguments
	var data any
	var err error
	switch params.Name {
	case toolLineStatus:
		data, err = s.Line.Status(ctx)
	case toolLineEvents:
		data, err = s.Line.Events(ctx, args.Since, args.Card, args.Station)
	case toolLineLogs:
		data, err = s.Line.Logs(ctx, args.Since, args.Station)
	case toolCardsList:
		// Card JSON is returned as the text itself, not encoded again.
		return rawResult(req.ID)(s.Cards.CardsList(ctx, station.ListFilter{Status: args.Status, Label: args.Label, Parent: args.Parent, Ready: args.Ready}))
	case toolCardsShow, toolCardsOffer, toolCardsClose, toolCardsComment:
		if args.ID == "" {
			return errorResponse(req.ID, codeInvalidParams, params.Name+" needs id")
		}
		switch params.Name {
		case toolCardsShow:
			return rawResult(req.ID)(s.Cards.CardShow(ctx, args.ID))
		case toolCardsOffer:
			return rawResult(req.ID)(s.Cards.CardOffer(ctx, args.ID))
		case toolCardsClose:
			if err := s.Cards.CardClose(ctx, args.ID, args.Reason); err != nil {
				return toolResult(req.ID, true, err.Error())
			}
			return toolResult(req.ID, false, "ok")
		default:
			if args.Text == "" {
				return errorResponse(req.ID, codeInvalidParams, params.Name+" needs text")
			}
			return rawResult(req.ID)(s.Cards.CardComment(ctx, args.ID, args.Text))
		}
	case toolCardsApprove, toolCardsUpdate, toolCardsReopen, toolCardsDepend:
		if args.ID == "" {
			return errorResponse(req.ID, codeInvalidParams, params.Name+" needs id")
		}
		switch params.Name {
		case toolCardsApprove:
			err = s.Cards.CardApprove(ctx, args.ID)
		case toolCardsUpdate:
			if args.Title == "" && args.Priority == nil {
				return errorResponse(req.ID, codeInvalidParams, params.Name+" needs title or priority")
			}
			update := station.CardUpdate{Priority: args.Priority}
			if args.Title != "" {
				update.Title = &args.Title
			}
			err = s.Cards.CardUpdate(ctx, args.ID, update)
		case toolCardsReopen:
			err = s.Cards.CardReopen(ctx, args.ID, args.Reason)
		default:
			if args.Blocker == "" {
				return errorResponse(req.ID, codeInvalidParams, params.Name+" needs blocker")
			}
			err = s.Cards.CardDepend(ctx, args.ID, args.Blocker)
		}
		if err != nil {
			return toolResult(req.ID, true, err.Error())
		}
		return toolResult(req.ID, false, "ok")
	case toolCardsCreate:
		if args.Title == "" || args.Type == "" {
			return errorResponse(req.ID, codeInvalidParams, params.Name+" needs title and type")
		}
		priority := 0
		if args.Priority != nil {
			priority = *args.Priority
		}
		return rawResult(req.ID)(s.Cards.CardCreate(ctx, station.NewCard{
			Title: args.Title, Description: args.Description, Type: args.Type, Priority: priority,
			Parent: args.Parent, Acceptance: args.Acceptance,
			Labels: args.Labels, Blocks: args.Blocks, BlockedBy: args.BlockedBy, Approve: args.Approve,
		}))
	case toolCardsLabelAdd, toolCardsLabelRemove:
		if args.ID == "" || args.Label == "" {
			return errorResponse(req.ID, codeInvalidParams, params.Name+" needs id and label")
		}
		change := station.LabelChange{Add: []string{args.Label}}
		if params.Name == toolCardsLabelRemove {
			change = station.LabelChange{Remove: []string{args.Label}}
		}
		if err := s.Labels.CardLabels(ctx, args.ID, change); err != nil {
			return toolResult(req.ID, true, err.Error())
		}
		return toolResult(req.ID, false, "ok")
	case toolReportsList:
		data, err = s.Line.ListReports(ctx, args.Prefix)
	case toolReportsGet:
		// Report bytes are returned as the text itself, not JSON-encoded.
		content, getErr := s.Line.GetReport(ctx, args.Key)
		if getErr != nil {
			return toolResult(req.ID, true, getErr.Error())
		}
		return toolResult(req.ID, false, string(content))
	case toolReportsPresign:
		var ttl time.Duration
		if args.TTL != "" {
			if ttl, err = time.ParseDuration(args.TTL); err != nil {
				return toolResult(req.ID, true, fmt.Sprintf("ttl %q: want a duration like 15m", args.TTL))
			}
		}
		data, err = s.Line.PresignReport(ctx, args.Key, ttl)
	case toolLineDoltSync:
		data, err = s.Sync.DoltSync(ctx)
	case toolLineSyncMaster:
		if args.Repo == "" {
			return errorResponse(req.ID, codeInvalidParams, params.Name+" needs repo")
		}
		var master string
		if master, err = s.Sync.SyncMaster(ctx, args.Repo); err == nil {
			data = map[string]string{"master": master}
		}
	case toolConstitutionGet:
		// The TOML is returned as the text itself, not JSON-encoded.
		content, getErr := s.Constitution.ConstitutionGet(ctx)
		if getErr != nil {
			return toolResult(req.ID, true, getErr.Error())
		}
		return toolResult(req.ID, false, string(content))
	case toolConstitutionLog:
		data, err = s.Constitution.ConstitutionLog(ctx)
	case toolConstitutionPropose:
		if args.TOML == "" {
			return errorResponse(req.ID, codeInvalidParams, params.Name+" needs toml")
		}
		var proposal int
		if proposal, err = s.Constitution.ConstitutionPropose(ctx, []byte(args.TOML)); err == nil {
			data = map[string]int{"proposal": proposal}
		}
	default:
		return errorResponse(req.ID, codeMethodNotFound, "unknown tool: "+params.Name)
	}
	if err != nil {
		return toolResult(req.ID, true, err.Error())
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return toolResult(req.ID, true, fmt.Sprintf("encode %s: %v", params.Name, err))
	}
	return toolResult(req.ID, false, string(encoded))
}

// rawResult turns a station call returning JSON bytes into a tool result that
// carries the bytes as text, or the station's error verbatim.
func rawResult(id json.RawMessage) func([]byte, error) response {
	return func(body []byte, err error) response {
		if err != nil {
			return toolResult(id, true, err.Error())
		}
		return toolResult(id, false, string(body))
	}
}

func toolResult(id json.RawMessage, isError bool, text string) response {
	return response{JSONRPC: "2.0", ID: id, Result: map[string]any{
		"isError": isError,
		"content": []map[string]string{{"type": "text", "text": text}},
	}}
}

func errorResponse(id json.RawMessage, code int, msg string) response {
	return response{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}
