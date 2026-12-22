package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateJSONSchema(t *testing.T) {
	if got, err := validateJSONSchema(nil); err != nil || got != nil {
		t.Fatalf("nil schema: got %q, err %v", got, err)
	}
	if got, err := validateJSONSchema(json.RawMessage("null")); err != nil || got != nil {
		t.Fatalf("null schema: got %q, err %v", got, err)
	}
	if _, err := validateJSONSchema(json.RawMessage(`["not","an","object"]`)); err == nil {
		t.Fatal("expected error for array schema")
	}
	if _, err := validateJSONSchema(json.RawMessage(`"string"`)); err == nil {
		t.Fatal("expected error for string schema")
	}
	valid := json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`)
	got, err := validateJSONSchema(valid)
	if err != nil || string(got) != string(valid) {
		t.Fatalf("valid schema: got %q, err %v", got, err)
	}
}

func TestOpenAIProviderResponseFormat(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`)
	p := &openAIProvider{id: "llamacpp", compat: true, llama: true}
	body := p.body(&ChatRequest{
		Model:      "test",
		Messages:   []Message{{Role: "user", Content: "hi"}},
		JSONSchema: raw,
	})
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ResponseFormat struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Name   string          `json:"name"`
				Strict bool            `json:"strict"`
				Schema json.RawMessage `json:"schema"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ResponseFormat.Type != "json_schema" {
		t.Fatalf("response_format.type = %q, want json_schema", decoded.ResponseFormat.Type)
	}
	if decoded.ResponseFormat.JSONSchema.Name != "response" || !decoded.ResponseFormat.JSONSchema.Strict {
		t.Fatalf("unexpected json_schema wrapper: %+v", decoded.ResponseFormat.JSONSchema)
	}
	if string(decoded.ResponseFormat.JSONSchema.Schema) != string(raw) {
		t.Fatalf("schema = %s, want %s", decoded.ResponseFormat.JSONSchema.Schema, raw)
	}
}

func TestOllamaProviderSchemaFormat(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}}}`)
	var gotFormat json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Format json.RawMessage `json:"format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode ollama request: %v", err)
		}
		gotFormat = req.Format
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Write([]byte(`{"message":{"content":"{\"answer\":\"42\"}"},"done":true,"done_reason":"stop"}` + "\n"))
	}))
	defer srv.Close()

	p := &ollamaProvider{id: "ollama", base: srv.URL}
	_, err := p.Stream(context.Background(), &ChatRequest{
		Model:      "llama3",
		Messages:   []Message{{Role: "user", Content: "hi"}},
		JSONSchema: raw,
	}, func(Delta) {})
	if err != nil {
		t.Fatal(err)
	}
	if string(gotFormat) != string(raw) {
		t.Fatalf("ollama format = %s, want %s", gotFormat, raw)
	}
}
