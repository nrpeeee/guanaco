package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTranscribeUsesSavedSettingAndStreams(t *testing.T) {
	var gotLen int64
	var gotBody string
	stt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLen = r.ContentLength
		b, _ := io.ReadAll(r.Body) // one Read may return only part of it
		gotBody = string(b)
		w.Write([]byte(`{"text":" hello "}`))
	}))
	defer stt.Close()
	a := newTestApp(t)
	a.store.PutSettings([]byte(`{"whisperUrl":"` + stt.URL + `"}`))
	audio := strings.Repeat("A", 200)
	rec := serve(a, "POST", "/api/transcribe?url=http://8.8.8.8", audio)
	if rec.Code != 200 || gotLen <= 0 || !strings.Contains(gotBody, audio) || !strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("status=%d len=%d body=%s", rec.Code, gotLen, rec.Body.String())
	}
}
