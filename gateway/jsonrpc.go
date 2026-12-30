package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
)

// rpcMsg is the subset of a JSON-RPC 2.0 message the gateway inspects.
type rpcMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type msgKind int

const (
	kindInvalid msgKind = iota
	kindRequest
	kindNotification
	kindResponse
)

func (m rpcMsg) hasID() bool { return len(m.ID) > 0 && string(m.ID) != "null" }

func classify(raw []byte) (rpcMsg, msgKind) {
	var m rpcMsg
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, kindInvalid
	}
	switch {
	case m.Method != "" && m.hasID():
		return m, kindRequest
	case m.Method != "":
		return m, kindNotification
	case len(m.Result) > 0 || len(m.Error) > 0:
		return m, kindResponse
	}
	return m, kindInvalid
}

// idKey normalizes a JSON-RPC id for map lookups.
func idKey(id json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, id); err == nil {
		return b.String()
	}
	return string(id)
}

func compactJSON(raw []byte) json.RawMessage {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return raw
	}
	return b.Bytes()
}

const (
	codeParseError   = -32700
	codeInvalidReq   = -32600
	codeGatewayError = -32000
)

func errorResponse(id json.RawMessage, code int, msg string) json.RawMessage {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	b, _ := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{JSONRPC: "2.0", ID: id, Error: struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}{code, msg}})
	return b
}

func resultResponse(id, result json.RawMessage) json.RawMessage {
	b, _ := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
	}{"2.0", id, result})
	return b
}

// errorResponseData is errorResponse with an error.data member.
func errorResponseData(id json.RawMessage, code int, msg string, data any) json.RawMessage {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": msg, "data": data},
	})
	return b
}

var errInvalidJSON = errors.New("invalid JSON")

// splitBatch accepts a single message or a JSON-RPC batch array.
func splitBatch(body []byte) ([]json.RawMessage, bool, error) {
	t := bytes.TrimSpace(body)
	if len(t) == 0 {
		return nil, false, errInvalidJSON
	}
	if t[0] == '[' {
		var arr []json.RawMessage
		if err := json.Unmarshal(t, &arr); err != nil {
			return nil, true, errInvalidJSON
		}
		if len(arr) == 0 {
			return nil, true, errInvalidJSON
		}
		return arr, true, nil
	}
	if !json.Valid(t) {
		return nil, false, errInvalidJSON
	}
	return []json.RawMessage{json.RawMessage(t)}, false, nil
}

func mediaType(contentType string) string {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return mt
}

// sseEvent is one server-sent event.
type sseEvent struct {
	ID    string
	Event string
	Data  []byte
}

// readSSE parses a text/event-stream and calls fn for each event with data.
func readSSE(r io.Reader, fn func(sseEvent) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var (
		ev      sseEvent
		data    bytes.Buffer
		hasData bool
		lastID  string
	)
	dispatch := func() error {
		defer func() { ev = sseEvent{}; data.Reset(); hasData = false }()
		if !hasData {
			return nil
		}
		ev.ID = lastID
		ev.Data = bytes.Clone(data.Bytes())
		return fn(ev)
	}
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			line = bytes.TrimRight(line, "\r\n")
			switch {
			case len(line) == 0:
				if e := dispatch(); e != nil {
					return e
				}
			case line[0] == ':':
				// comment / keep-alive
			default:
				field, value, _ := bytes.Cut(line, []byte(":"))
				value = bytes.TrimPrefix(value, []byte(" "))
				switch string(field) {
				case "data":
					if hasData {
						data.WriteByte('\n')
					}
					data.Write(value)
					hasData = true
				case "event":
					ev.Event = string(value)
				case "id":
					lastID = string(value)
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return dispatch()
			}
			return err
		}
	}
}

// writeSSE writes one message event. msg must be compact JSON (no newlines).
func writeSSE(w io.Writer, msg []byte) error {
	_, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
	return err
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

func newLineReader(r io.Reader) *bufio.Reader { return bufio.NewReaderSize(r, 1<<20) }
