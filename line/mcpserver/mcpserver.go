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

	"github.com/Fewbytes/sweatshop/line/station"
)

const protocolVersion = "2024-11-05"

// maxMessageBytes bounds one JSON-RPC line; bufio's 64KB default would end
// the session on a large request.
const maxMessageBytes = 16 << 20

// JSON-RPC 2.0 error codes.
const (
	codeParseError     = -32700
	codeMethodNotFound = -32601
	codeInvalidParams  = -32602
)

// StatusSource is the station API operation behind the line_status tool;
// station.Client implements it.
type StatusSource interface {
	Status(ctx context.Context) (station.Status, error)
}

// Server serves MCP requests, one JSON object per line, for one station
// client.
type Server struct {
	Status StatusSource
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

const toolLineStatus = "line_status"

var toolList = []toolInfo{{
	Name:        toolLineStatus,
	Description: "Read-only snapshot of the line: master commit, stations, held cards, budgets and andon state.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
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
			"serverInfo":      map[string]string{"name": "sweatshop-line"},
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
		Name string `json:"name"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return errorResponse(req.ID, codeInvalidParams, err.Error())
	}
	if params.Name != toolLineStatus {
		return errorResponse(req.ID, codeMethodNotFound, "unknown tool: "+params.Name)
	}
	st, err := s.Status.Status(ctx)
	if err != nil {
		return toolResult(req.ID, true, err.Error())
	}
	encoded, err := json.Marshal(st)
	if err != nil {
		return toolResult(req.ID, true, fmt.Sprintf("encode status: %v", err))
	}
	return toolResult(req.ID, false, string(encoded))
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
