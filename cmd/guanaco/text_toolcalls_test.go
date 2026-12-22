package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExtractTextToolCalls(t *testing.T) {
	tm := map[string]mcpTool{
		"code-sandbox__run_code":  {Server: "code-sandbox", Name: "run_code"},
		"code-sandbox__read_file": {Server: "code-sandbox", Name: "read_file"},
		"notes__read_file":        {Server: "notes", Name: "read_file"},
	}
	cases := []struct {
		name, in, wantNS, wantArgs, wantRest string
		n                                    int
	}{
		{"bare", `{"name":"code-sandbox__run_code","arguments":{"language":"python","code":"print(1)"}}`, "code-sandbox__run_code", `{"language":"python","code":"print(1)"}`, "", 1},
		{"bare name", ` {"name":"run_code","parameters":{"code":"x"}} `, "code-sandbox__run_code", `{"code":"x"}`, "", 1},
		{"fenced", "I'll run it.\n```json\n{\"name\":\"sandbox.run_code\",\"arguments\":{\"a\":{\"b\":1}}}\n```", "code-sandbox__run_code", `{"a":{"b":1}}`, "I'll run it.", 1},
		{"tagged", "<tool_call>\n{\"tool\":\"run_code\",\"args\":\"{\\\"code\\\":\\\"1\\\"}\"}\n</tool_call>", "code-sandbox__run_code", `{"code":"1"}`, "", 1},
		{"array", `[{"name":"run_code","arguments":{}},{"name":"code-sandbox__read_file","arguments":{"path":"a"}}]`, "code-sandbox__run_code", `{}`, "", 2},
		{"no args", `{"name":"run_code"}`, "code-sandbox__run_code", `{}`, "", 1},
	}
	for _, c := range cases {
		calls, rest := extractTextToolCalls(c.in, tm)
		if len(calls) != c.n || calls[0].Name != c.wantNS || rest != c.wantRest {
			t.Errorf("%s: %+v rest %q", c.name, calls, rest)
			continue
		}
		var got, want any
		json.Unmarshal(calls[0].Args, &got)
		json.Unmarshal([]byte(c.wantArgs), &want)
		if gb, _ := json.Marshal(got); string(gb) != mustJSON(want) {
			t.Errorf("%s: args %s", c.name, calls[0].Args)
		}
		if calls[0].ID == "" {
			t.Errorf("%s: no id", c.name)
		}
	}
	// Left alone: unknown or ambiguous tools, plain JSON data, prose.
	for _, in := range []string{
		`{"name":"delete_everything","arguments":{}}`,
		`{"name":"read_file","arguments":{"path":"a"}}`, // two servers have one
		`{"name":"Alice","age":3}`,
		"Here is the config:\n```json\n{\"port\": 8080}\n```",
		"Just text.",
	} {
		if calls, rest := extractTextToolCalls(in, tm); calls != nil || rest != in {
			t.Errorf("%q gave %+v, %q", in, calls, rest)
		}
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestSplitLeadingThink(t *testing.T) {
	th, rest := splitLeadingThink("<think>plan</think>\n{\"name\":\"x\"}")
	if th != "<think>plan</think>\n\n" || rest != "\n{\"name\":\"x\"}" {
		t.Errorf("%q %q", th, rest)
	}
	if th, rest := splitLeadingThink("no think"); th != "" || rest != "no think" {
		t.Errorf("%q %q", th, rest)
	}
}

// A local model that writes its tool call into the text: /api/chat takes it out
// and sends it as a tool call, with the text that is left.
func TestChatTurnsTextToolCallIntoACall(t *testing.T) {
	for _, tc := range []struct{ name, reply, wantContent string }{
		{"fenced", "Let me run it.\n```json\n{\"name\": \"run_code\", \"arguments\": {\"language\": \"python\", \"code\": \"print(2+2)\"}}\n```", "Let me run it."},
		{"bare", `{"name":"code-sandbox__run_code","arguments":"{\"language\":\"python\",\"code\":\"print(2+2)\"}"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, part := range []string{tc.reply[:len(tc.reply)/2], tc.reply[len(tc.reply)/2:]} {
					b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": part}}}})
					fmt.Fprintf(w, "data: %s\n\n", b)
				}
				io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
			}))
			defer srv.Close()
			a := newTestApp(t)
			dir := t.TempDir()
			creds, _ := NewCredStore(dir, dir)
			reg, err := NewRegistry(dir, NewOllamaRef("http://127.0.0.1:1"), creds, false, false)
			if err != nil {
				t.Fatal(err)
			}
			reg.Update("llamacpp", func(c *ProviderConfig) error { c.BaseURL, c.Enabled = srv.URL+"/v1", true; return nil })
			a.reg = reg
			a.rag, _ = newRagStore(t.TempDir())
			a.mcp, _ = newMCPHub(t.TempDir())
			if _, err := a.mcp.Upsert(mcpCfg{Name: "code-sandbox", Command: "guanaco", Args: []string{"mcp-sandbox"}, Enabled: true}); err != nil {
				t.Fatal(err)
			}
			a.mcp.start = func(ctx context.Context, c mcpCfg) (*mcpConn, error) {
				return &mcpConn{cfg: c, dead: make(chan struct{}), tools: []mcpTool{{Server: c.ID, Name: "run_code"}, {Server: c.ID, Name: "read_file", ReadOnly: true}}}, nil
			}
			rec := serve(a, "POST", "/api/chat", `{"provider":"llamacpp","model":"m","tools":true,"messages":[{"role":"user","content":"2+2?"}]}`)
			var calls []map[string]any
			var replaced *string
			for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
				var ev map[string]any
				json.Unmarshal([]byte(line), &ev)
				switch ev["t"] {
				case "error":
					t.Fatalf("error: %v", ev)
				case "tool_calls":
					for _, c := range ev["calls"].([]any) {
						calls = append(calls, c.(map[string]any))
					}
					if s, ok := ev["replace_content"].(string); ok {
						replaced = &s
					}
				}
			}
			if len(calls) != 1 || calls[0]["ns"] != "code-sandbox__run_code" || calls[0]["known"] != true || calls[0]["tool"] != "run_code" {
				t.Fatalf("calls: %v\n%s", calls, rec.Body)
			}
			if args, _ := calls[0]["args"].(map[string]any); args["code"] != "print(2+2)" {
				t.Errorf("args: %v", calls[0]["args"])
			}
			if replaced == nil || *replaced != tc.wantContent {
				t.Errorf("replace_content: %v", replaced)
			}
		})
	}
}
