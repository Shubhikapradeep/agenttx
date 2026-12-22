package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// RunMCP serves AgentTx to a coding agent over the Model Context Protocol
// (JSON-RPC, one message per line on stdin and stdout). It does no storage of
// its own: every tool call goes to an AgentTx server over HTTP, so several
// agents, each with its own MCP process and name, share one set of documents.
func RunMCP(baseURL, agent string, in io.Reader, out io.Writer) error {
	c := &mcpServer{base: strings.TrimRight(baseURL, "/"), agent: agent, http: &http.Client{Timeout: 30 * time.Second}}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	enc := json.NewEncoder(out)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			enc.Encode(map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
			continue
		}
		if len(req.ID) == 0 { // a notification: no reply
			continue
		}
		result, rpcErr := c.handle(req.Method, req.Params)
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if rpcErr != nil {
			resp["error"] = rpcErr
		} else {
			resp["result"] = result
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

type mcpServer struct {
	base, agent string
	http        *http.Client
}

var mcpTools = []map[string]any{
	{
		"name":        "agenttx_read",
		"description": "Read a shared document. Returns its version and its lines. Remember the version: a write must say which version it was based on.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"doc"}, "properties": map[string]any{
			"doc": map[string]any{"type": "string", "description": "document name, for example 'plan'"}}},
	},
	{
		"name":        "agenttx_write",
		"description": "Replace a shared document with the lines you give, based on the version you read. If another agent changed the document since, the write is refused: you get the current document and who changed it, so you can merge and retry. (If the document's policy merges additions, a stale write that only adds lines is merged for you and the reply says merged: true.) If the document requires approval for deleting lines, a write that deletes lines is held and you get an approval id: check it with agenttx_approval_status. Use agenttx_append instead if you only want to add a line.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"doc", "base_version", "facts"}, "properties": map[string]any{
			"doc":          map[string]any{"type": "string"},
			"base_version": map[string]any{"type": "integer", "description": "the version you read"},
			"facts":        map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "the complete new list of lines"}}},
	},
	{
		"name":        "agenttx_claim",
		"description": "Announce that you are about to work on something ('payment terms', 'auth module'). If another agent already claimed it you are told who, and should pick something else or wait. Claims expire on their own (default 60 seconds) and do not block anyone's writes.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"doc", "target"}, "properties": map[string]any{
			"doc": map[string]any{"type": "string"}, "target": map[string]any{"type": "string"},
			"ttl_seconds": map[string]any{"type": "integer", "description": "how long to hold it, 1 to 600"}}},
	},
	{
		"name":        "agenttx_release",
		"description": "Give up a claim you hold when you are done.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"doc", "target"}, "properties": map[string]any{
			"doc": map[string]any{"type": "string"}, "target": map[string]any{"type": "string"}}},
	},
	{
		"name":        "agenttx_approval_status",
		"description": "Check a write that was held for human approval (agenttx_write answered 'held' with an id). Statuses: pending, approved, rejected, stale. If stale, read the document again and redo your change.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "integer"}}},
	},
	{
		"name":        "agenttx_list",
		"description": "List the shared documents on the server, with each one's current version and number of lines.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
	},
	{
		"name":        "agenttx_history",
		"description": "See how a document changed: for each recent version, which agent wrote it and which lines it added and removed. Use it after a refused write to see what the other agents did, or to find out who removed a line.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"doc"}, "properties": map[string]any{
			"doc":  map[string]any{"type": "string"},
			"last": map[string]any{"type": "integer", "description": "how many recent versions, default 20"}}},
	},
	{
		"name":        "agenttx_append",
		"description": "Add one line to a shared document without losing anyone else's lines. Reads the latest version, adds your line, and retries if someone wrote in between.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"doc", "fact"}, "properties": map[string]any{
			"doc": map[string]any{"type": "string"}, "fact": map[string]any{"type": "string"}}},
	},
	{
		"name":        "agenttx_actions",
		"description": "List every write attempt on a document, in order: which agent, which lines it added and removed, and what happened (write, merged, held, stale, stopped; for held writes, who decided and why). Use it to find the step where something went wrong before replaying.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"doc"}, "properties": map[string]any{
			"doc": map[string]any{"type": "string"}}},
	},
	{
		"name":        "agenttx_replay",
		"description": "Rewind and replay: copy the document as it was just before action 'from' into a new document, re-apply that action and the later ones with other settings, and compare. Use it to check whether a protection would have stopped a bad write. The original is never changed. Replays assume agents make the same edits as before.",
		"inputSchema": map[string]any{"type": "object", "required": []string{"doc", "from"}, "properties": map[string]any{
			"doc":              map[string]any{"type": "string"},
			"from":             map[string]any{"type": "integer", "description": "action number from agenttx_actions"},
			"reviewer":         map[string]any{"type": "string", "description": `"rules" to let the rules reviewer decide writes that delete lines, or ""`},
			"approve_removals": map[string]any{"type": "boolean", "description": "hold writes that delete lines"},
			"decide":           map[string]any{"type": "string", "description": `for held writes with no reviewer: "recorded" (default), "approve" or "reject"`}}},
	},
}

func (c *mcpServer) handle(method string, params json.RawMessage) (any, map[string]any) {
	switch method {
	case "initialize":
		var p struct{ ProtocolVersion string }
		json.Unmarshal(params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2024-11-05"
		}
		return map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "agenttx", "version": "0.1"},
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": mcpTools}, nil
	case "tools/call":
		var p struct {
			Name      string
			Arguments map[string]any
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, map[string]any{"code": -32602, "message": "bad params"}
		}
		text, isErr := c.call(p.Name, p.Arguments)
		return map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": isErr}, nil
	}
	return nil, map[string]any{"code": -32601, "message": "method not found: " + method}
}

func (c *mcpServer) call(name string, args map[string]any) (string, bool) {
	if name == "agenttx_approval_status" {
		id, ok := args["id"].(float64)
		if !ok {
			return "missing 'id'", true
		}
		code, _, body, err := c.do("GET", "/v1/approvals/"+strconv.Itoa(int(id)), "", nil)
		return reply(code, body, err, 200)
	}
	if name == "agenttx_list" {
		code, _, body, err := c.do("GET", "/v1/docs", "", nil)
		return reply(code, body, err, 200)
	}
	doc, _ := args["doc"].(string)
	if doc == "" {
		return "missing 'doc'", true
	}
	switch name {
	case "agenttx_claim":
		target, _ := args["target"].(string)
		raw, _ := json.Marshal(map[string]any{"target": target, "ttl_seconds": args["ttl_seconds"]})
		code, _, body, err := c.do("POST", "/v1/docs/"+url.PathEscape(doc)+"/claims", "", raw)
		return reply(code, body, err, 200)
	case "agenttx_release":
		target, _ := args["target"].(string)
		raw, _ := json.Marshal(map[string]any{"target": target})
		code, _, body, err := c.do("POST", "/v1/docs/"+url.PathEscape(doc)+"/release", "", raw)
		return reply(code, body, err, 200)
	case "agenttx_history":
		last := 20
		if n, ok := args["last"].(float64); ok && n >= 1 {
			last = int(n)
		}
		code, _, body, err := c.do("GET", "/v1/docs/"+url.PathEscape(doc)+"/history?last="+strconv.Itoa(last), "", nil)
		return reply(code, body, err, 200)
	case "agenttx_actions":
		code, _, body, err := c.do("GET", "/v1/docs/"+url.PathEscape(doc)+"/actions", "", nil)
		return reply(code, body, err, 200)
	case "agenttx_replay":
		opts := map[string]any{"from": args["from"]}
		for _, k := range []string{"reviewer", "approve_removals", "decide"} {
			if v, ok := args[k]; ok {
				opts[k] = v
			}
		}
		raw, _ := json.Marshal(opts)
		code, _, body, err := c.do("POST", "/v1/docs/"+url.PathEscape(doc)+"/replay", "", raw)
		return reply(code, body, err, 200)
	case "agenttx_read":
		code, _, body, err := c.do("GET", "/v1/docs/"+url.PathEscape(doc), "", nil)
		return reply(code, body, err, 200)
	case "agenttx_write":
		v, ok := args["base_version"].(float64)
		raw, _ := json.Marshal(map[string]any{"facts": args["facts"]})
		if !ok || args["facts"] == nil {
			return "missing 'base_version' or 'facts'", true
		}
		code, _, body, err := c.do("PUT", "/v1/docs/"+url.PathEscape(doc), strconv.Itoa(int(v)), raw)
		return reply(code, body, err, 200, 202)
	case "agenttx_append":
		fact, _ := args["fact"].(string)
		if fact == "" {
			return "missing 'fact'", true
		}
		for try := 0; try < 20; try++ {
			code, _, body, err := c.do("GET", "/v1/docs/"+url.PathEscape(doc), "", nil)
			if err != nil || code != 200 {
				return reply(code, body, err, 200)
			}
			var cur Doc
			json.Unmarshal(body, &cur)
			raw, _ := json.Marshal(map[string]any{"facts": append(cur.Facts, fact)})
			code, _, body, err = c.do("PUT", "/v1/docs/"+url.PathEscape(doc), strconv.Itoa(cur.Version), raw)
			if err != nil || code != http.StatusConflict {
				return reply(code, body, err, 200)
			}
		}
		return "gave up after 20 stale writes; the document is very busy", true
	}
	return "unknown tool " + name, true
}

func reply(code int, body []byte, err error, want ...int) (string, bool) {
	if err != nil {
		return "AgentTx server unreachable: " + err.Error(), true
	}
	if !slices.Contains(want, code) {
		return fmt.Sprintf("refused (%d): %s", code, strings.TrimSpace(string(body))), true
	}
	return strings.TrimSpace(string(body)), false
}

func (c *mcpServer) do(method, p, ifMatch string, body []byte) (int, http.Header, []byte, error) {
	req, err := http.NewRequest(method, c.base+p, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("X-Agent", c.agent)
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	return res.StatusCode, res.Header, data, err
}
