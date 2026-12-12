package localai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSummarizeErrorHidesTranscript(t *testing.T) {
	const transcript = "private fixture words"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"cannot process: ` + transcript + `"}`))
	}))
	defer server.Close()

	client, err := New(server.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Summarize(context.Background(), transcript)
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatal("expected HTTP 400 error")
	}
	if strings.Contains(err.Error(), transcript) {
		t.Fatal("server error exposed transcript text")
	}
}
