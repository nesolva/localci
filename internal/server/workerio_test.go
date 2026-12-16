package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nesolva/localci/internal/suite"
)

// drainSink reads whatever a call sends and says how its read ended.
type drainSink struct{ readErr chan error }

func (d drainSink) Report(p []byte) error { return nil }
func (d drainSink) Log(p []byte) error    { return nil }
func (d drainSink) Artifacts(r io.Reader) error {
	_, err := io.Copy(io.Discard, r)
	d.readErr <- err
	return err
}

// A worker whose body stops arriving while its connection stays open ends the call with an error once the upload
// has been silent for the deadline, instead of holding the handler (and the shard's sink) for good.
func TestUploadDeadlineEndsAStalledBody(t *testing.T) {
	h := NewWorkerHub(time.Minute)
	h.beat("w1", 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sink := drainSink{readErr: make(chan error, 1)}
	go h.RunShard(ctx, suite.RemoteJob{Run: "1", Shard: 1, Gen: 1}, sink)
	if h.claim(context.Background(), "w1", 2*time.Second) == nil {
		t.Fatal("the worker was given no shard")
	}

	was := uploadIdle
	uploadIdle = 50 * time.Millisecond
	defer func() { uploadIdle = was }()
	s := &Server{hub: h}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /{run}/{shard}/{gen}/{what}", func(w http.ResponseWriter, r *http.Request) {
		s.workerShardOut(w, r.WithContext(context.WithValue(r.Context(), workerCtxKey{}, "w1")))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	pr, pw := io.Pipe()
	defer pw.Close()
	go pw.Write([]byte("some bytes, then nothing")) // the body starts and never ends
	resp, err := http.Post(srv.URL+"/1/1/1/artifacts", "application/x-tar", pr)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("a stalled upload was answered %d, want 400", resp.StatusCode)
	}
	if err := <-sink.readErr; err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Errorf("the sink's read ended with %v, want a timeout", err)
	}
}
