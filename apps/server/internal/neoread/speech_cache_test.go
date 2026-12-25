package neoread

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"neoread.local/server/internal/diagnostics"
)

func speechCacheDoc(t *testing.T, s *Server) Document {
	t.Helper()
	return organizationDoc(t, s)
}

func speechCacheDocNamed(t *testing.T, s *Server, name string) Document {
	t.Helper()
	raw := append(append([]byte(nil), sample(t, "reading-notes.pdf")...), []byte("\n% "+name+"\n")...)
	w := upload(t, s, name+".pdf", raw)
	if w.Code != 201 {
		t.Fatalf("upload %s: %d %s", name, w.Code, w.Body.String())
	}
	var d Document
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func speechCacheConfig(t *testing.T, s *Server, endpoint string, model, voice string, key *string) speechConfig {
	t.Helper()
	return saveSpeech(t, s, speechConfig{
		Provider: "openai",
		BaseURL:  endpoint,
		Model:    model,
		Voice:    voice,
	}, key)
}

func speechCacheInput(t *testing.T, cfg speechConfig, docID, text string) *bytes.Reader {
	t.Helper()
	body, err := json.Marshal(struct {
		Revision   string `json:"revision"`
		DocumentID string `json:"documentId,omitempty"`
		Text       string `json:"text"`
	}{cfg.Revision, docID, text})
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(body)
}

func speechCachePrefetchBody(t *testing.T, cfg speechConfig, scope string, texts []string) *bytes.Reader {
	t.Helper()
	body, err := json.Marshal(struct {
		Revision string   `json:"revision"`
		Scope    string   `json:"scope"`
		Texts    []string `json:"texts"`
	}{cfg.Revision, scope, texts})
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(body)
}

func speechCacheCheckBody(t *testing.T, revision string, texts []string) *bytes.Reader {
	t.Helper()
	body, err := json.Marshal(struct {
		Revision string   `json:"revision"`
		Texts    []string `json:"texts"`
	}{revision, texts})
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(body)
}

func speechCacheCall(t *testing.T, s *Server, cfg speechConfig, docID, text string) *httptest.ResponseRecorder {
	t.Helper()
	return request(t, s, http.MethodPost, "/api/speech", speechCacheInput(t, cfg, docID, text))
}

func speechCacheStartPrefetch(t *testing.T, s *Server, d Document, cfg speechConfig, scope string, texts []string) *httptest.ResponseRecorder {
	t.Helper()
	return request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/prefetch", speechCachePrefetchBody(t, cfg, scope, texts))
}

func waitSpeechPrefetch(t *testing.T, s *Server, docID, state string) speechPrefetchStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		w := request(t, s, http.MethodGet, "/api/documents/"+docID+"/speech/prefetch", nil)
		if w.Code != 200 {
			t.Fatalf("prefetch status: %d %s", w.Code, w.Body.String())
		}
		var got speechPrefetchStatus
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.State == state {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("prefetch did not reach state %q", state)
	return speechPrefetchStatus{}
}

func speechRequestAsync(s *Server, ctx context.Context, body *bytes.Reader) <-chan *httptest.ResponseRecorder {
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:17840/api/speech", body)
		r.Header.Set("Authorization", "Bearer test-secret")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		result <- w
	}()
	return result
}

func waitSpeechFlightWaiters(t *testing.T, s *Server, docID string, count int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s.speechCache.mu.Lock()
		got := 0
		for key, flight := range s.speechCache.flights {
			if strings.HasPrefix(key, docID+":") {
				got = flight.waiters
				break
			}
		}
		s.speechCache.mu.Unlock()
		if got == count {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("speech flight did not reach %d waiters", count)
}

func TestSpeechDocumentCachePlaybackAndPreviewIsolation(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-cache-audio"))
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "test-model", "voice", nil)

	first := speechCacheCall(t, s, cfg, d.ID, "cache sentence")
	second := speechCacheCall(t, s, cfg, d.ID, "cache sentence")
	if first.Code != 200 || first.Header().Get("X-NeoRead-Speech-Cache") != "miss" || second.Code != 200 || second.Header().Get("X-NeoRead-Speech-Cache") != "hit" || calls.Load() != 1 {
		t.Fatalf("document cache miss/hit mismatch: first=%d/%s second=%d/%s calls=%d", first.Code, first.Header().Get("X-NeoRead-Speech-Cache"), second.Code, second.Header().Get("X-NeoRead-Speech-Cache"), calls.Load())
	}
	if second.Header().Get("Cache-Control") != "no-store" || second.Header().Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("cache response headers: %v", second.Header())
	}

	preview := speechCacheCall(t, s, cfg, "", "preview-only sentence")
	if preview.Code != 200 || preview.Header().Get("X-NeoRead-Speech-Cache") != "" || calls.Load() != 2 {
		t.Fatalf("preview request unexpectedly used document cache: status=%d calls=%d", preview.Code, calls.Load())
	}
	if s.hasSpeechCache(d.ID, speechCacheKey(cfg, "preview-only sentence")) {
		t.Fatal("preview-only request wrote to the document cache")
	}
}

func TestSpeechCacheKeyTracksSynthesisSettingsOnly(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-settings"))
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1/", "model-a", "voice-a", nil)
	if got := speechCacheCall(t, s, cfg, d.ID, "same text"); got.Code != 200 {
		t.Fatal(got.Body.String())
	}
	baseKey := speechCacheKey(cfg, " same text ")

	rotated := "new-key"
	cfg = saveSpeech(t, s, cfg, &rotated)
	if speechCacheKey(cfg, "same text") != baseKey || speechCacheCall(t, s, cfg, d.ID, "same text").Header().Get("X-NeoRead-Speech-Cache") != "hit" {
		t.Fatal("key rotation or revision changed the audio cache key")
	}
	nameBody, _ := json.Marshal(struct {
		speechConfig
		VoiceName string `json:"voiceName"`
	}{cfg, "Reader label"})
	nameSave := request(t, s, http.MethodPut, "/api/speech/config", bytes.NewReader(nameBody))
	var named speechConfig
	if nameSave.Code != 200 || json.Unmarshal(nameSave.Body.Bytes(), &named) != nil || named.Revision != cfg.Revision {
		t.Fatalf("voice note changed revision: %d %s", nameSave.Code, nameSave.Body.String())
	}
	cfg = named
	if got := speechCacheCall(t, s, cfg, d.ID, "same text"); got.Header().Get("X-NeoRead-Speech-Cache") != "hit" {
		t.Fatal("voice note invalidated the cache")
	}

	// Switching only the model (same provider, baseUrl, voice) changes the
	// canonical key for new writes while reusing already-cached sentences.
	prevKey := speechCacheKey(cfg, "same text")
	cfg.Model = "model-b"
	cfg = saveSpeech(t, s, cfg, nil)
	if speechCacheKey(cfg, "same text") == prevKey {
		t.Fatal("model change did not change canonical speechCacheKey")
	}
	if got := speechCacheCall(t, s, cfg, d.ID, "same text"); got.Code != 200 || got.Header().Get("X-NeoRead-Speech-Cache") != "hit" {
		t.Fatalf("model change did not reuse sibling-model cache: %d %s", got.Code, got.Header().Get("X-NeoRead-Speech-Cache"))
	}

	// Switching voice or service must miss cache.
	cfg.Voice = "voice-b"
	cfg = saveSpeech(t, s, cfg, nil)
	if got := speechCacheCall(t, s, cfg, d.ID, "same text"); got.Code != 200 || got.Header().Get("X-NeoRead-Speech-Cache") != "miss" {
		t.Fatalf("voice change did not miss: %d %s", got.Code, got.Header().Get("X-NeoRead-Speech-Cache"))
	}
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-other-service"))
	}))
	defer second.Close()
	cfg.BaseURL = second.URL + "/v1"
	cfg = saveSpeech(t, s, cfg, nil)
	if got := speechCacheCall(t, s, cfg, d.ID, "same text"); got.Code != 200 || got.Header().Get("X-NeoRead-Speech-Cache") != "miss" {
		t.Fatalf("service change did not miss: %d", got.Code)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 upstream syntheses (initial, voice change, service change), got %d", calls.Load())
	}

	encoded, _ := json.Marshal([]string{"v1", cfg.Provider, strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"), cfg.Model, cfg.Voice, "same text"})
	digest := sha256.Sum256(encoded)
	if want := hex.EncodeToString(digest[:]); speechCacheKey(cfg, "same text") != want {
		t.Fatalf("cache key does not match canonical array hash")
	}
}

func TestSpeechCacheFlightsShareAndCancelIndependently(t *testing.T) {
	t.Run("cancel one of two waiters", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		started, release := make(chan struct{}, 1), make(chan struct{})
		var calls atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			started <- struct{}{}
			<-release
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-shared"))
		}))
		defer upstream.Close()
		cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
		ctxA, cancelA := context.WithCancel(context.Background())
		defer cancelA()
		a := speechRequestAsync(s, ctxA, speechCacheInput(t, cfg, d.ID, "shared sentence"))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream did not start")
		}
		b := speechRequestAsync(s, context.Background(), speechCacheInput(t, cfg, d.ID, "shared sentence"))
		waitSpeechFlightWaiters(t, s, d.ID, 2)
		cancelA()
		select {
		case <-a:
		case <-time.After(2 * time.Second):
			t.Fatal("canceled waiter did not exit")
		}
		close(release)
		if got := <-b; got.Code != 200 || got.Header().Get("X-NeoRead-Speech-Cache") != "miss" || calls.Load() != 1 {
			t.Fatalf("remaining waiter failed: %d calls=%d", got.Code, calls.Load())
		}
	})

	t.Run("last waiter cancels upstream", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		started, stopped := make(chan struct{}), make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
			close(stopped)
		}))
		defer upstream.Close()
		cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
		ctx, cancel := context.WithCancel(context.Background())
		result := speechRequestAsync(s, ctx, speechCacheInput(t, cfg, d.ID, "cancel sentence"))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("upstream did not start")
		}
		cancel()
		select {
		case <-result:
		case <-time.After(2 * time.Second):
			t.Fatal("request did not cancel")
		}
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("unique waiter did not cancel upstream")
		}
	})

	t.Run("playback and prefetch share one flight", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		started, release := make(chan struct{}, 1), make(chan struct{})
		var calls atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			started <- struct{}{}
			<-release
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-mixed"))
		}))
		defer upstream.Close()
		cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
		play := speechRequestAsync(s, context.Background(), speechCacheInput(t, cfg, d.ID, "mixed sentence"))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("playback did not start")
		}
		post := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"mixed sentence"})
		if post.Code != 200 {
			t.Fatalf("prefetch: %d %s", post.Code, post.Body.String())
		}
		waitSpeechFlightWaiters(t, s, d.ID, 2)
		close(release)
		if got := <-play; got.Code != 200 {
			t.Fatal(got.Body.String())
		}
		status := waitSpeechPrefetch(t, s, d.ID, "completed")
		if status.Completed != 1 || calls.Load() != 1 {
			t.Fatalf("prefetch did not share playback: %+v calls=%d", status, calls.Load())
		}
	})
}

func TestSpeechCacheCheckIsLocalAndCountsRunes(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-check"))
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
	if got := speechCacheCall(t, s, cfg, d.ID, "已缓存"); got.Code != 200 {
		t.Fatal(got.Body.String())
	}
	beforeCalls := calls.Load()
	w := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, []string{" 已缓存 ", "缺少文本", "缺少文本"}))
	var result struct {
		Total, Cached, Missing, MissingChars, CacheFiles int
		CacheBytes                                       int64
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Total != 2 || result.Cached != 1 || result.Missing != 1 || result.MissingChars != 4 || result.CacheFiles != 1 || result.CacheBytes == 0 || calls.Load() != beforeCalls {
		t.Fatalf("cache check result: %d %s calls=%d", w.Code, w.Body.String(), calls.Load())
	}
	if blank := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, []string{"  "})); blank.Code != 400 {
		t.Fatalf("blank text item should be rejected: %d %s", blank.Code, blank.Body.String())
	}
	if padded := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, []string{" " + strings.Repeat("字", 1000)})); padded.Code != 400 {
		t.Fatalf("raw >1000 rune item should be rejected: %d %s", padded.Code, padded.Body.String())
	}
	empty := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, []string{}))
	if empty.Code != 200 || !strings.Contains(empty.Body.String(), `"total":0`) {
		t.Fatalf("empty cache check should be allowed: %d %s", empty.Code, empty.Body.String())
	}

	oldRevision := cfg.Revision
	key := "rotated-key"
	cloud := saveSpeech(t, s, speechConfig{Provider: "fish", BaseURL: "https://api.fish.audio", Model: "s3-pro", Revision: cfg.Revision}, &key)
	emptyKey := ""
	withoutKey := saveSpeech(t, s, speechConfig{Provider: "fish", BaseURL: "https://api.fish.audio", Model: "s3-pro", Revision: cloud.Revision}, &emptyKey)
	noKeyCheck := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, withoutKey.Revision, []string{"local check"}))
	if noKeyCheck.Code != 200 {
		t.Fatalf("cache check incorrectly required a Key: %d %s", noKeyCheck.Code, noKeyCheck.Body.String())
	}
	stale := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, oldRevision, []string{}))
	if stale.Code != 409 || !strings.Contains(stale.Body.String(), `"code":"speech_config_conflict"`) {
		t.Fatalf("old revision was accepted or missing code: %d %s", stale.Code, stale.Body.String())
	}
}

func TestSpeechPrefetchConcurrencyResumeAndProviderFailures(t *testing.T) {
	t.Run("two remote workers and resume", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		var calls, active, maxActive atomic.Int32
		release := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			n := active.Add(1)
			for {
				old := maxActive.Load()
				if n <= old || maxActive.CompareAndSwap(old, n) {
					break
				}
			}
			<-release
			active.Add(-1)
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-prefetch"))
		}))
		defer upstream.Close()
		cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
		texts := []string{"first", "second", "third"}
		started := speechCacheStartPrefetch(t, s, d, cfg, "both", texts)
		if started.Code != 200 || !strings.Contains(started.Body.String(), `"state":"running"`) {
			t.Fatalf("prefetch did not start: %d %s", started.Code, started.Body.String())
		}
		deadline := time.Now().Add(2 * time.Second)
		for maxActive.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if maxActive.Load() != 2 {
			t.Fatalf("remote prefetch concurrency=%d", maxActive.Load())
		}
		if repeated := speechCacheStartPrefetch(t, s, d, cfg, "both", texts); repeated.Code != 409 {
			t.Fatalf("reentrant prefetch returned %d", repeated.Code)
		}
		close(release)
		status := waitSpeechPrefetch(t, s, d.ID, "completed")
		if status.Completed != 3 || status.Synthesized != 3 || status.Failed != 0 || calls.Load() != 3 {
			t.Fatalf("prefetch counts: %+v calls=%d", status, calls.Load())
		}
		resume := speechCacheStartPrefetch(t, s, d, cfg, "both", texts)
		if resume.Code != 200 {
			t.Fatalf("resume: %d %s", resume.Code, resume.Body.String())
		}
		status = waitSpeechPrefetch(t, s, d.ID, "completed")
		if status.Cached != 3 || status.Synthesized != 0 || calls.Load() != 3 {
			t.Fatalf("resume did not skip cached items: %+v calls=%d", status, calls.Load())
		}
	})

	t.Run("local provider uses one worker", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		var calls, active, maxActive atomic.Int32
		release := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			n := active.Add(1)
			for {
				old := maxActive.Load()
				if n <= old || maxActive.CompareAndSwap(old, n) {
					break
				}
			}
			<-release
			active.Add(-1)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write([]byte("RIFF0000WAVE-local"))
		}))
		defer upstream.Close()
		cfg := saveSpeech(t, s, speechConfig{Provider: "kokoro", BaseURL: upstream.URL + "/v1", Model: "kokoro", Voice: "af_heart"}, nil)
		if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"local one", "local two"}); w.Code != 200 {
			t.Fatalf("start: %d %s", w.Code, w.Body.String())
		}
		deadline := time.Now().Add(2 * time.Second)
		for calls.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(30 * time.Millisecond)
		if calls.Load() != 1 || maxActive.Load() != 1 {
			t.Fatalf("local prefetch concurrency: calls=%d max=%d", calls.Load(), maxActive.Load())
		}
		close(release)
		status := waitSpeechPrefetch(t, s, d.ID, "completed")
		if status.Completed != 2 || calls.Load() != 2 {
			t.Fatalf("local prefetch did not finish serially: %+v calls=%d", status, calls.Load())
		}
	})

	for _, upstreamStatus := range []int{401, 429} {
		t.Run(fmt.Sprintf("upstream %d fails fast", upstreamStatus), func(t *testing.T) {
			s := testServer(t)
			d := speechCacheDoc(t, s)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(upstreamStatus)
				_, _ = w.Write([]byte("sensitive upstream body"))
			}))
			defer upstream.Close()
			cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
			if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"fail this"}); w.Code != 200 {
				t.Fatalf("start: %d %s", w.Code, w.Body.String())
			}
			status := waitSpeechPrefetch(t, s, d.ID, "failed")
			if status.Failed != 1 || strings.Contains(status.Error, "sensitive upstream body") || status.Error == "" {
				t.Fatalf("unsafe or missing prefetch error: %+v", status)
			}
		})
	}
}

func TestSpeechPrefetchDeleteWaitsForCancellation(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	started, stopped := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(stopped)
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
	if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"cancel me"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("prefetch did not reach upstream")
	}
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- request(t, s, http.MethodDelete, "/api/documents/"+d.ID+"/speech/prefetch", nil) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("DELETE did not cancel upstream")
	}
	w := <-result
	var status speechPrefetchStatus
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &status) != nil || status.State != "canceled" {
		t.Fatalf("DELETE did not return canceled status: %d %s", w.Code, w.Body.String())
	}
}

func TestSpeechConfigChangesCancelPrefetchButVoiceNotesDoNot(t *testing.T) {
	t.Run("model change cancels with safe reason", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		started := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
		}))
		defer upstream.Close()
		cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model-a", "voice", nil)
		if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"cancel on config change"}); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		<-started
		cfg.Model = "model-b"
		saveSpeech(t, s, cfg, nil)
		status := waitSpeechPrefetch(t, s, d.ID, "failed")
		if status.Error != "朗读设置已更改，预下载已停止" {
			t.Fatalf("wrong config-change message: %+v", status)
		}
	})

	t.Run("voice note leaves current job running", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		started, release := make(chan struct{}), make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-note"))
		}))
		defer upstream.Close()
		cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
		if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"note change"}); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		<-started
		body, _ := json.Marshal(struct {
			speechConfig
			VoiceName string `json:"voiceName"`
		}{cfg, "Narrator"})
		if w := request(t, s, http.MethodPut, "/api/speech/config", bytes.NewReader(body)); w.Code != 200 {
			t.Fatalf("save note: %d %s", w.Code, w.Body.String())
		}
		close(release)
		status := waitSpeechPrefetch(t, s, d.ID, "completed")
		if status.Completed != 1 {
			t.Fatalf("voice note interrupted prefetch: %+v", status)
		}
	})
}

func TestSpeechCacheClearCancelsFlightsAndPreventsDirtyWrites(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	started, stopped := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "audio/mpeg")
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
			close(stopped)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-after-clear"))
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
	if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"clear race"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	<-started
	genBefore := s.speechCacheGeneration(d.ID)
	cleared := request(t, s, http.MethodDelete, "/api/documents/"+d.ID+"/speech/cache", nil)
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("cache clear did not cancel upstream")
	}
	if cleared.Code != 200 {
		t.Fatalf("clear: %d %s", cleared.Code, cleared.Body.String())
	}
	if s.speechCacheGeneration(d.ID) <= genBefore || s.hasSpeechCache(d.ID, speechCacheKey(cfg, "clear race")) {
		t.Fatal("clear allowed an in-flight result to repopulate the cache")
	}
	status := waitSpeechPrefetch(t, s, d.ID, "idle")
	if status.Completed != 0 || status.CacheFiles != 0 {
		t.Fatalf("clear did not reset task and file counts: %+v", status)
	}
	if got := speechCacheCall(t, s, cfg, d.ID, "clear race"); got.Code != 200 || got.Header().Get("X-NeoRead-Speech-Cache") != "miss" || !s.hasSpeechCache(d.ID, speechCacheKey(cfg, "clear race")) {
		t.Fatalf("new post-clear request was trapped in old generation: %d", got.Code)
	}

	// Verify an in-flight live playback request interrupted by cache clear gets 409 (not empty 200).
	liveStarted := make(chan struct{})
	liveUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.(http.Flusher).Flush()
		close(liveStarted)
		<-r.Context().Done()
	}))
	defer liveUpstream.Close()
	liveCfg := saveSpeech(t, s, speechConfig{
		Provider: "openai",
		BaseURL:  liveUpstream.URL + "/v1",
		Model:    "model",
		Voice:    "voice-live",
		Revision: cfg.Revision,
	}, nil)
	liveRes := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		liveRes <- speechCacheCall(t, s, liveCfg, d.ID, "live clear race")
	}()
	<-liveStarted
	if w := request(t, s, http.MethodDelete, "/api/documents/"+d.ID+"/speech/cache", nil); w.Code != 200 {
		t.Fatalf("clear during live playback: %d %s", w.Code, w.Body.String())
	}
	if rec := <-liveRes; rec.Code != 409 || !strings.Contains(rec.Body.String(), `"code":"speech_cache_clearing"`) {
		t.Fatalf("expected 409 speech_cache_clearing for live playback interrupted by clear, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestSpeechTimeoutFailsPrefetchAndReturns504(t *testing.T) {
	oldTimeout := speechSynthTimeout
	speechSynthTimeout = 60 * time.Millisecond
	t.Cleanup(func() { speechSynthTimeout = oldTimeout })

	s := testServer(t)
	d := speechCacheDoc(t, s)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)

	live := speechCacheCall(t, s, cfg, d.ID, "slow live sentence")
	if live.Code != 504 {
		t.Fatalf("expected 504 on live synthesis timeout, got %d %s", live.Code, live.Body.String())
	}
	if w := speechCacheStartPrefetch(t, s, d, cfg, "translation", []string{"slow prefetch sentence"}); w.Code != 200 {
		t.Fatalf("prefetch start failed: %d %s", w.Code, w.Body.String())
	}
	status := waitSpeechPrefetch(t, s, d.ID, "failed")
	if status.Completed != 0 || status.Failed != 1 || !strings.Contains(status.Error, "超时") {
		t.Fatalf("timeout prefetch should fail with 0 completed: %+v", status)
	}
}

func TestSpeechFlightBlocksLifecycleUntilWriteExits(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(t *testing.T, s *Server, d Document)
	}{
		{
			name: "delete",
			act: func(t *testing.T, s *Server, d Document) {
				rec := request(t, s, http.MethodDelete, "/api/documents/"+d.ID, nil)
				if rec.Code != 204 {
					t.Errorf("delete failed: %d %s", rec.Code, rec.Body.String())
				}
			},
		},
		{
			name: "trash",
			act: func(t *testing.T, s *Server, d Document) {
				rec := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/trash", nil)
				if rec.Code != 200 {
					t.Errorf("trash failed: %d %s", rec.Code, rec.Body.String())
				}
			},
		},
		{
			name: "server_close",
			act: func(t *testing.T, s *Server, _ Document) {
				s.Close()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			d := speechCacheDoc(t, s)
			enteredWrite := make(chan struct{})
			releaseWrite := make(chan struct{})
			var once atomic.Bool
			speechCacheBeforeWrite = func(docID string) {
				if docID == d.ID && once.CompareAndSwap(false, true) {
					close(enteredWrite)
					<-releaseWrite
				}
			}
			t.Cleanup(func() { speechCacheBeforeWrite = nil })

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/mpeg")
				_, _ = w.Write([]byte("ID3-barrier"))
			}))
			defer upstream.Close()
			cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)

			reqCtx, reqCancel := context.WithCancel(t.Context())
			req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "http://127.0.0.1:17840/api/speech", speechCacheInput(t, cfg, d.ID, "write barrier"))
			req.Header.Set("Authorization", "Bearer test-secret")
			liveDone := make(chan struct{})
			go func() {
				defer close(liveDone)
				s.Handler().ServeHTTP(httptest.NewRecorder(), req)
			}()

			<-enteredWrite
			// Caller cancels while the detached flight is inside writeSpeechCache.
			reqCancel()
			<-liveDone

			actionDone := make(chan struct{})
			go func() {
				defer close(actionDone)
				tc.act(t, s, d)
			}()

			select {
			case <-actionDone:
				t.Fatalf("%s returned before flight write exited", tc.name)
			case <-time.After(120 * time.Millisecond):
			}

			close(releaseWrite)
			select {
			case <-actionDone:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s did not complete after releasing write", tc.name)
			}
			if tc.name == "delete" {
				if _, err := os.Stat(filepath.Join(s.Store.Root, "cache", d.ID)); !os.IsNotExist(err) {
					t.Fatalf("cache directory was recreated after document deletion: %v", err)
				}
			}
		})
	}
}

func TestSpeechPrefetchStartInitialSnapshotConcurrentConfigSave(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model-a", "voice-a", nil)

	pausedAtSnapshot := make(chan struct{})
	releaseBoth := make(chan struct{})
	var once atomic.Bool
	speechPrefetchBeforeInitialSnapshot = func(docID string) {
		if docID == d.ID && once.CompareAndSwap(false, true) {
			close(pausedAtSnapshot)
			<-releaseBoth
		}
	}
	t.Cleanup(func() { speechPrefetchBeforeInitialSnapshot = nil })

	startDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		startDone <- speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"race sentence"})
	}()

	<-pausedAtSnapshot
	// Release the initial snapshot read and concurrent PUT /api/speech/config
	// from the same barrier so -race catches any unsynchronized access.
	saveReady := make(chan struct{})
	saveDone := make(chan struct{})
	go func() {
		defer close(saveDone)
		nextCfg := cfg
		nextCfg.Voice = "voice-b"
		close(saveReady)
		<-releaseBoth
		saveSpeech(t, s, nextCfg, nil)
	}()
	<-saveReady
	close(releaseBoth)

	rec := <-startDone
	<-saveDone
	if rec.Code != 200 {
		t.Fatalf("prefetch start failed: %d %s", rec.Code, rec.Body.String())
	}
	status := waitSpeechPrefetch(t, s, d.ID, "failed")
	if status.Error != "朗读设置已更改，预下载已停止" {
		t.Fatalf("expected config-change failure after concurrent save, got %+v", status)
	}
}

func TestSpeechCheckStopsReadingRemainingFilesWhenCanceled(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-check-cancel"))
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)

	texts := []string{"first sentence", "second sentence", "third sentence", "fourth sentence"}
	for _, text := range texts {
		if res := speechCacheCall(t, s, cfg, d.ID, text); res.Code != 200 {
			t.Fatalf("seed %q: %d", text, res.Code)
		}
	}

	reqCtx, reqCancel := context.WithCancel(t.Context())
	var inspected atomic.Int32
	speechCacheBeforeCheckRead = func(docID, _ string) {
		if docID == d.ID && inspected.Add(1) == 1 {
			reqCancel()
		}
	}
	t.Cleanup(func() { speechCacheBeforeCheckRead = nil })

	req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "http://127.0.0.1:17840/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, texts))
	req.Header.Set("Authorization", "Bearer test-secret")
	s.Handler().ServeHTTP(httptest.NewRecorder(), req)
	if got := inspected.Load(); got != 1 {
		t.Fatalf("canceled cache check continued reading remaining files: inspected=%d want=1", got)
	}
}

func TestSpeechLivePlaybackTrashedDocumentReturnsDocumentUnavailable(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)

	liveRes := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		liveRes <- speechCacheCall(t, s, cfg, d.ID, "trash during playback")
	}()
	<-started
	if w := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/trash", nil); w.Code != 200 {
		t.Fatalf("trash: %d %s", w.Code, w.Body.String())
	}
	rec := <-liveRes
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), `"code":"document_unavailable"`) {
		t.Fatalf("expected 409 document_unavailable when trashing during playback, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestSpeechPrefetchDiagnosticsRecordUpstreamStatusWithoutLeakingSecrets(t *testing.T) {
	s := testServer(t)
	logs, err := diagnostics.New(filepath.Join(s.Store.Root, "logs"), "session", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	s.SetDiagnostics(logs)
	d := speechCacheDoc(t, s)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("PRIVATE-UPSTREAM-RATE-LIMIT-BODY"))
	}))
	defer upstream.Close()
	secretKey := "sk-super-secret-speech-key"
	cfg := saveSpeech(t, s, speechConfig{
		Provider: "openai",
		BaseURL:  upstream.URL + "/v1",
		Model:    "tts-1",
		Voice:    "alloy",
	}, &secretKey)
	// Attach a voice nickname to verify it is also never written to diagnostics.
	noteBody, _ := json.Marshal(struct {
		speechConfig
		VoiceName string `json:"voiceName"`
	}{cfg, "SecretNickname42"})
	if w := request(t, s, http.MethodPut, "/api/speech/config", bytes.NewReader(noteBody)); w.Code != 200 {
		t.Fatalf("save note: %d %s", w.Code, w.Body.String())
	}
	if w := speechCacheStartPrefetch(t, s, d, cfg, "translation", []string{"SensitiveDocumentSentence99"}); w.Code != 200 {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	waitSpeechPrefetch(t, s, d.ID, "failed")
	if w := request(t, s, http.MethodDelete, "/api/documents/"+d.ID+"/speech/cache", nil); w.Code != 200 {
		t.Fatalf("clear: %d %s", w.Code, w.Body.String())
	}

	entries, err := os.ReadDir(logs.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, entry := range entries {
		data, readErr := os.ReadFile(filepath.Join(logs.Dir, entry.Name()))
		if readErr != nil {
			t.Fatal(readErr)
		}
		all.Write(data)
	}
	content := all.String()
	for _, want := range []string{
		`"event":"speech.prefetch.start"`,
		`"event":"speech.prefetch.finish"`,
		`"upstreamStatus":429`,
		`"reasonCode":"upstream_status"`,
		`"event":"speech.cache.cleared"`,
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("diagnostics missing %s in:\n%s", want, content)
		}
	}
	for _, forbidden := range []string{
		"SensitiveDocumentSentence99",
		secretKey,
		"SecretNickname42",
		"PRIVATE-UPSTREAM-RATE-LIMIT-BODY",
		upstream.URL,
	} {
		if strings.Contains(content, forbidden) {
			t.Fatalf("diagnostics leaked forbidden value %q", forbidden)
		}
	}
}

func TestSpeechIntegrityBypassCacheAndStrictSpeechInput(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	var mode atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			// Truncated response: declares 100 bytes, sends 5 bytes.
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("ID3-x"))
		case 1:
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-fresh-audio"))
		case 2:
			// Header-only 12-byte WAV has no audio samples and must be rejected.
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write([]byte("RIFF0000WAVE"))
		case 3:
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-replaced-audio"))
		}
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)

	// Truncated upstream body must be rejected and not cached.
	if trunc := speechCacheCall(t, s, cfg, d.ID, "truncated"); trunc.Code != 502 {
		t.Fatalf("expected 502 for truncated audio, got %d %s", trunc.Code, trunc.Body.String())
	}
	if s.hasSpeechCache(d.ID, speechCacheKey(cfg, "truncated")) {
		t.Fatal("truncated audio was cached")
	}

	// Header-only 12-byte WAV from upstream must be rejected and not cached.
	mode.Store(2)
	if headerOnly := speechCacheCall(t, s, cfg, d.ID, "header only wav"); headerOnly.Code != 502 {
		t.Fatalf("expected 502 for 12-byte header-only WAV, got %d %s", headerOnly.Code, headerOnly.Body.String())
	}
	if s.hasSpeechCache(d.ID, speechCacheKey(cfg, "header only wav")) {
		t.Fatal("header-only WAV was cached")
	}

	// Corrupt or truncated files on disk must fail integrity verification in both
	// hasSpeechCache/check and readSpeechCache, and prefetch must re-synthesize them.
	mode.Store(1)
	if okRes := speechCacheCall(t, s, cfg, d.ID, "disk tamper"); okRes.Code != 200 {
		t.Fatalf("seed cache: %d %s", okRes.Code, okRes.Body.String())
	}
	dir := filepath.Join(s.Store.Root, "cache", d.ID, "speech")
	tamperKey := speechCacheKey(cfg, "disk tamper")
	// Truncate the cached MP3 on disk while leaving .meta untouched.
	if err := os.WriteFile(filepath.Join(dir, tamperKey+".mp3"), []byte("ID3"), 0600); err != nil {
		t.Fatal(err)
	}
	if s.hasSpeechCache(d.ID, tamperKey) {
		t.Fatal("truncated MP3 on disk was treated as valid cache hit")
	}
	chk := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, []string{"disk tamper"}))
	if chk.Code != 200 || !strings.Contains(chk.Body.String(), `"cached":0,"missing":1`) {
		t.Fatalf("checkSpeechCache counted truncated MP3 as cached: %d %s", chk.Code, chk.Body.String())
	}
	if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"disk tamper"}); w.Code != 200 {
		t.Fatalf("prefetch repair: %d %s", w.Code, w.Body.String())
	}
	repaired := waitSpeechPrefetch(t, s, d.ID, "completed")
	if repaired.Synthesized != 1 || repaired.Cached != 0 {
		t.Fatalf("prefetch skipped truncated cache entry: %+v", repaired)
	}

	// Same-length bit corruption must fail SHA-256 verification and be excluded
	// from checkSpeechCache's cacheFiles while diskBytes/residualFiles remain visible.
	if err := os.WriteFile(filepath.Join(dir, tamperKey+".mp3"), []byte("ID3-corrupt-aud"), 0600); err != nil {
		t.Fatal(err)
	}
	if s.hasSpeechCache(d.ID, tamperKey) {
		t.Fatal("bit-corrupted MP3 passed SHA-256 verification")
	}
	corruptChk := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, []string{"disk tamper"}))
	var corruptRes struct {
		Cached, Missing, CacheFiles, ResidualFiles int
		CacheBytes, DiskBytes                      int64
	}
	if corruptChk.Code != 200 || json.Unmarshal(corruptChk.Body.Bytes(), &corruptRes) != nil || corruptRes.Cached != 0 || corruptRes.Missing != 1 || corruptRes.CacheFiles != 0 || corruptRes.ResidualFiles < 1 || corruptRes.DiskBytes <= 0 {
		t.Fatalf("same-length corrupt check inconsistent: %d %s", corruptChk.Code, corruptChk.Body.String())
	}

	// Header-only 12-byte WAV with matching .meta must still be rejected.
	badWavKey := speechCacheKey(cfg, "corrupt wav")
	headerOnlyWav := []byte("RIFF0000WAVE")
	wavSum := sha256.Sum256(headerOnlyWav)
	if err := os.WriteFile(filepath.Join(dir, badWavKey+".wav"), headerOnlyWav, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, badWavKey+".wav.meta"), []byte(fmt.Sprintf("v1 %d %s\n", len(headerOnlyWav), hex.EncodeToString(wavSum[:]))), 0600); err != nil {
		t.Fatal(err)
	}
	if s.hasSpeechCache(d.ID, badWavKey) {
		t.Fatal("12-byte header-only WAV was treated as valid cache hit")
	}

	// Validly cached file that fails client decode can be refreshed with bypassCache: true
	// and must actually overwrite the stored audio bytes on disk.
	if seed := speechCacheCall(t, s, cfg, d.ID, "bypass target"); seed.Code != 200 || seed.Body.String() != "ID3-fresh-audio" {
		t.Fatalf("seed bypass target: %d %s", seed.Code, seed.Body.String())
	}
	mode.Store(3)
	bypassBody := fmt.Sprintf(`{"revision":%q,"documentId":%q,"text":"bypass target","bypassCache":true}`, cfg.Revision, d.ID)
	bypass := request(t, s, http.MethodPost, "/api/speech", strings.NewReader(bypassBody))
	if bypass.Code != 200 || bypass.Header().Get("X-NeoRead-Speech-Cache") != "miss" || bypass.Body.String() != "ID3-replaced-audio" {
		t.Fatalf("bypassCache did not refresh audio: %d %s", bypass.Code, bypass.Body.String())
	}
	if hit := speechCacheCall(t, s, cfg, d.ID, "bypass target"); hit.Code != 200 || hit.Header().Get("X-NeoRead-Speech-Cache") != "hit" || hit.Body.String() != "ID3-replaced-audio" {
		t.Fatalf("bypassCache did not overwrite disk file: %d %s", hit.Code, hit.Body.String())
	}
	explicitFalse := fmt.Sprintf(`{"revision":%q,"documentId":%q,"text":"bypass target","bypassCache":false}`, cfg.Revision, d.ID)
	if hit := request(t, s, http.MethodPost, "/api/speech", strings.NewReader(explicitFalse)); hit.Code != 200 || hit.Header().Get("X-NeoRead-Speech-Cache") != "hit" {
		t.Fatalf("explicit bypassCache:false failed: %d %s", hit.Code, hit.Body.String())
	}

	// Strict POST /api/speech decoding: reject trailing JSON, invalid documentId, and invalid bypassCache.
	for _, bad := range []string{
		fmt.Sprintf(`{"revision":%q,"text":"ok"} {}`, cfg.Revision),
		fmt.Sprintf(`{"revision":%q,"text":"ok","documentId":""}`, cfg.Revision),
		fmt.Sprintf(`{"revision":%q,"text":"ok","documentId":null}`, cfg.Revision),
		fmt.Sprintf(`{"revision":%q,"text":"ok","bypassCache":null}`, cfg.Revision),
		fmt.Sprintf(`{"revision":%q,"text":"ok","bypassCache":"true"}`, cfg.Revision),
		fmt.Sprintf(`{"revision":%q,"text":%q}`, cfg.Revision, " "+strings.Repeat("a", 1000)),
	} {
		if got := request(t, s, http.MethodPost, "/api/speech", strings.NewReader(bad)); got.Code != 400 {
			t.Fatalf("accepted invalid /api/speech body %s: %d %s", bad, got.Code, got.Body.String())
		}
	}
}

func TestSpeechDocumentDeleteAndServerCloseJoinPrefetch(t *testing.T) {
	t.Run("document deletion removes cache directory", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		started, stopped := make(chan struct{}), make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
			close(stopped)
		}))
		defer upstream.Close()
		cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
		cacheDir := filepath.Join(s.Store.Root, "cache", d.ID, "speech")
		if err := os.MkdirAll(cacheDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, "seed.mp3"), []byte("audio"), 0600); err != nil {
			t.Fatal(err)
		}
		if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"delete me"}); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		<-started
		if w := request(t, s, http.MethodDelete, "/api/documents/"+d.ID, nil); w.Code != 204 {
			t.Fatalf("delete: %d %s", w.Code, w.Body.String())
		}
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("document deletion did not stop upstream")
		}
		if _, err := os.Stat(filepath.Join(s.Store.Root, "cache", d.ID)); !os.IsNotExist(err) {
			t.Fatalf("document cache directory remains after deletion: %v", err)
		}
	})

	t.Run("moving to trash cancels prefetch", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		started, stopped := make(chan struct{}), make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
			close(stopped)
		}))
		defer upstream.Close()
		cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
		if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"trash me"}); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		<-started
		if w := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/trash", nil); w.Code != 200 {
			t.Fatalf("trash: %d %s", w.Code, w.Body.String())
		}
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("moving document to trash did not stop upstream")
		}
		if status := s.speechPrefetchStatusFor(d.ID); status.State != "canceled" {
			t.Fatalf("trash cancellation state: %+v", status)
		}
	})

	t.Run("Server.Close waits for prefetch", func(t *testing.T) {
		s := testServer(t)
		d := speechCacheDoc(t, s)
		started, stopped := make(chan struct{}), make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "audio/mpeg")
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
			close(stopped)
		}))
		defer upstream.Close()
		cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
		if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"close me"}); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		<-started
		closed := make(chan struct{})
		go func() { s.Close(); close(closed) }()
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("Server.Close did not cancel upstream")
		}
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("Server.Close returned before joining prefetch")
		}
		status := s.speechPrefetchStatusFor(d.ID)
		if status.State != "canceled" {
			t.Fatalf("close state: %+v", status)
		}
	})
}

func TestSpeechCacheStrictInputsFilesystemSafetyAndDocumentStates(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	w := request(t, s, http.MethodGet, "/api/documents/"+d.ID+"/speech/prefetch", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"idle"`) {
		t.Fatalf("unconfigured status: %d %s", w.Code, w.Body.String())
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-safe"))
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
	endpoint := "/api/documents/" + d.ID + "/speech/cache/check"
	for _, body := range []string{
		`{"revision":"` + cfg.Revision + `","texts":[],"unknown":true}`,
		`{"revision":"` + cfg.Revision + `","texts":[]} {}`,
		`{"revision":"` + cfg.Revision + `","texts":["` + strings.Repeat("x", 1001) + `"]}`,
		`{"revision":"` + cfg.Revision + `","texts":null}`,
		`{"revision":"` + cfg.Revision + `","texts":[null]}`,
	} {
		if got := request(t, s, http.MethodPost, endpoint, strings.NewReader(body)); got.Code != 400 {
			t.Fatalf("accepted invalid cache check body: %d %s", got.Code, got.Body.String())
		}
	}
	tooLarge := `{"revision":"` + cfg.Revision + `","texts":["` + strings.Repeat("x", (4<<20)) + `"]}`
	if got := request(t, s, http.MethodPost, endpoint, strings.NewReader(tooLarge)); got.Code != 400 {
		t.Fatalf("accepted oversized body: %d", got.Code)
	}
	badPrefetch := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/prefetch", strings.NewReader(`{"revision":"`+cfg.Revision+`","scope":"source","texts":[null]}`))
	if badPrefetch.Code != 400 {
		t.Fatalf("accepted non-string prefetch text: %d", badPrefetch.Code)
	}

	cacheRoot := filepath.Join(s.Store.Root, "cache")
	if err := os.MkdirAll(cacheRoot, 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(cacheRoot, d.ID)); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if started := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"prefetch safe write"}); started.Code != 200 {
		t.Fatalf("prefetch should start: %d %s", started.Code, started.Body.String())
	}
	failedWrite := waitSpeechPrefetch(t, s, d.ID, "failed")
	if failedWrite.Error != "无法写入本地语音缓存" {
		t.Fatalf("prefetch write failure was not reported: %+v", failedWrite)
	}
	play := speechCacheCall(t, s, cfg, d.ID, "safe write")
	if play.Code != 200 {
		t.Fatalf("cache failure blocked playback: %d %s", play.Code, play.Body.String())
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("cache followed document symlink: entries=%d err=%v", len(entries), err)
	}
	if _, err := os.Stat(filepath.Join(outside, "speech")); !os.IsNotExist(err) {
		t.Fatalf("cache created through symlink: %v", err)
	}
	if err := os.Remove(filepath.Join(cacheRoot, d.ID)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cacheRoot, d.ID, "speech")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	validData := []byte("12345")
	validSum := sha256.Sum256(validData)
	if err := os.WriteFile(filepath.Join(dir, "valid.mp3"), validData, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "valid.mp3.meta"), []byte(fmt.Sprintf("v1 %d %s\n", len(validData), hex.EncodeToString(validSum[:]))), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "orphan.mp3"), []byte("12345"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "truncated.mp3"), []byte("123"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "truncated.mp3.meta"), []byte(fmt.Sprintf("v1 999 %s\n", hex.EncodeToString(validSum[:]))), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty.wav"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".tmp-pending.mp3"), []byte("temporary"), 0600); err != nil {
		t.Fatal(err)
	}
	large, err := os.Create(filepath.Join(dir, "too-large.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	if err := large.Truncate(maxSpeechAudio + 1); err != nil {
		t.Fatal(err)
	}
	_ = large.Close()
	if err := os.Symlink(filepath.Join(dir, "valid.mp3"), filepath.Join(dir, "link.wav")); err != nil {
		t.Fatal(err)
	}
	stats := request(t, s, http.MethodGet, "/api/documents/"+d.ID+"/speech/prefetch", nil)
	var statStatus speechPrefetchStatus
	if stats.Code != 200 || json.Unmarshal(stats.Body.Bytes(), &statStatus) != nil || statStatus.CacheFiles != 1 || statStatus.CacheBytes != 5 || statStatus.ResidualFiles < 3 || statStatus.DiskBytes <= 5 {
		t.Fatalf("cache scan unexpected valid/residual stats: %d %s", stats.Code, stats.Body.String())
	}

	if got := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/trash", nil); got.Code != 200 {
		t.Fatal(got.Body.String())
	}
	if got := request(t, s, http.MethodGet, "/api/documents/"+d.ID+"/speech/prefetch", nil); got.Code != 409 {
		t.Fatalf("trashed document accepted: %d %s", got.Code, got.Body.String())
	}
}

func TestSpeechServicePoolPrioritizesLivePlaybackOverPrefetch(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	releaseFirstTwo := make(chan struct{}, 2)
	var entered atomic.Int32
	var inFlight, maxInFlight atomic.Int32
	orderMu := make(chan struct{}, 1)
	orderMu <- struct{}{}
	var order []string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		cur := inFlight.Add(1)
		for {
			old := maxInFlight.Load()
			if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		<-orderMu
		order = append(order, body.Input)
		orderMu <- struct{}{}

		if entered.Add(1) <= 2 {
			<-releaseFirstTwo
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-prio-" + body.Input))
	}))
	defer upstream.Close()
	defer close(releaseFirstTwo)
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "qwen3-tts-0.6b", "Vivian", nil)
	pool := s.speechPoolFor(cfg)

	// Two workers on one document occupy both service slots.
	if w := speechCacheStartPrefetch(t, s, d, cfg, "translation", []string{"pf-1", "pf-2"}); w.Code != 200 {
		t.Fatalf("start prefetch: %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for entered.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if entered.Load() != 2 {
		t.Fatalf("expected 2 concurrent prefetch workers, got %d", entered.Load())
	}

	other := speechCacheDocNamed(t, s, "queued")
	if w := speechCacheStartPrefetch(t, s, other, cfg, "source", []string{"pf-3"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSpeechPool(t, pool, 2, 0, 1)

	// Queue a canceled high-priority waiter to verify cancellation does not leak slots.
	cancelCtx, cancelWait := context.WithCancel(t.Context())
	canceledDone := speechRequestAsync(s, cancelCtx, speechCacheInput(t, cfg, d.ID, "canceled-live"))
	waitSpeechPool(t, pool, 2, 1, 1)
	cancelWait()
	<-canceledDone
	waitSpeechPool(t, pool, 2, 0, 1)

	// Queue a real high-priority live playback request while both slots are busy.
	liveDone := speechRequestAsync(s, t.Context(), speechCacheInput(t, cfg, d.ID, "live-urgent"))
	waitSpeechPool(t, pool, 2, 1, 1)
	// Release only one slot so the observed request order is deterministic.
	releaseFirstTwo <- struct{}{}
	liveRec := <-liveDone
	if liveRec.Code != 200 || liveRec.Body.String() != "ID3-prio-live-urgent" {
		t.Fatalf("live playback failed: %d %s", liveRec.Code, liveRec.Body.String())
	}
	releaseFirstTwo <- struct{}{}
	waitSpeechPrefetch(t, s, other.ID, "completed")
	status := waitSpeechPrefetch(t, s, d.ID, "completed")
	waitSpeechPool(t, pool, 0, 0, 0)
	if status.Completed != 2 {
		t.Fatalf("prefetch did not finish: %+v", status)
	}
	if maxInFlight.Load() > 2 {
		t.Fatalf("exceeded service concurrency cap 2: max=%d", maxInFlight.Load())
	}
	<-orderMu
	gotOrder := append([]string(nil), order...)
	orderMu <- struct{}{}
	if len(gotOrder) != 4 || gotOrder[2] != "live-urgent" {
		t.Fatalf("expected live-urgent to preempt queued pf-3, got order %v", gotOrder)
	}
}

func TestSpeechVoicesDiscoveryAndSilentFallback(t *testing.T) {
	s := testServer(t)
	var mode atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/voices" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if mode.Load() == 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"voices":[{"id":"Vivian","name":"Vivian"},{"id":"Serena","name":"Serena"},{"id":"Vivian","name":"Duplicate"}]}`))
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "qwen3-tts-0.6b", "Vivian", nil)

	body := fmt.Sprintf(`{"provider":"openai","baseUrl":%q,"revision":%q}`, cfg.BaseURL, cfg.Revision)
	okRes := request(t, s, http.MethodPost, "/api/speech/voices", strings.NewReader(body))
	var catalog speechVoiceCatalog
	if okRes.Code != 200 || json.Unmarshal(okRes.Body.Bytes(), &catalog) != nil || len(catalog.Voices) != 2 || catalog.Voices[0].ID != "Vivian" || catalog.Voices[1].ID != "Serena" {
		t.Fatalf("voices discovery failed: %d %s", okRes.Code, okRes.Body.String())
	}

	// Upstream 404 must silently return 200 with empty list so UI keeps manual input.
	mode.Store(1)
	fallbackRes := request(t, s, http.MethodPost, "/api/speech/voices", strings.NewReader(body))
	var emptyCatalog speechVoiceCatalog
	if fallbackRes.Code != 200 || json.Unmarshal(fallbackRes.Body.Bytes(), &emptyCatalog) != nil || emptyCatalog.Voices == nil || len(emptyCatalog.Voices) != 0 {
		t.Fatalf("expected silent empty voices on 404, got %d %s", fallbackRes.Code, fallbackRes.Body.String())
	}

	// Stale revision must return 409 speech_config_conflict.
	staleBody := fmt.Sprintf(`{"provider":"openai","baseUrl":%q,"revision":"stale-rev"}`, cfg.BaseURL)
	staleRes := request(t, s, http.MethodPost, "/api/speech/voices", strings.NewReader(staleBody))
	if staleRes.Code != 409 || !strings.Contains(staleRes.Body.String(), `"code":"speech_config_conflict"`) {
		t.Fatalf("expected 409 conflict on stale revision, got %d %s", staleRes.Code, staleRes.Body.String())
	}
}

func TestSpeechCacheManifestSummaryAndIntegrity(t *testing.T) {
	s := testServer(t)
	docFull := speechCacheDocNamed(t, s, "full-paper")
	docPartial := speechCacheDocNamed(t, s, "partial-paper")
	docLegacy := speechCacheDocNamed(t, s, "legacy-paper")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-manifest-audio"))
	}))
	defer upstream.Close()

	cfgA := speechCacheConfig(t, s, upstream.URL+"/v1", "qwen3-tts-0.6b", "Vivian", nil)

	// 1. Full document prefetch -> readyForActiveConfig = true.
	if w := speechCacheStartPrefetch(t, s, docFull, cfgA, "translation", []string{"句一。", "句二。"}); w.Code != 200 {
		t.Fatalf("start full: %d %s", w.Code, w.Body.String())
	}
	waitSpeechPrefetch(t, s, docFull.ID, "completed")

	// 2. Partial document prefetch (completeDocument: false) -> readyForActiveConfig = false.
	partialBody := fmt.Sprintf(`{"revision":%q,"scope":"source","completeDocument":false,"texts":["部分句。"]}`, cfgA.Revision)
	if w := request(t, s, http.MethodPost, "/api/documents/"+docPartial.ID+"/speech/prefetch", strings.NewReader(partialBody)); w.Code != 200 {
		t.Fatalf("start partial: %d %s", w.Code, w.Body.String())
	}
	waitSpeechPrefetch(t, s, docPartial.ID, "completed")

	// Invalid completeDocument (null) must return 400.
	badComplete := fmt.Sprintf(`{"revision":%q,"scope":"source","completeDocument":null,"texts":["a"]}`, cfgA.Revision)
	if w := request(t, s, http.MethodPost, "/api/documents/"+docPartial.ID+"/speech/prefetch", strings.NewReader(badComplete)); w.Code != 400 {
		t.Fatalf("expected 400 on null completeDocument, got %d", w.Code)
	}

	// 3. Legacy audio cache without manifest.json -> unverified = true, readyForActiveConfig = false, files kept.
	if res := speechCacheCall(t, s, cfgA, docLegacy.ID, "旧缓存句。"); res.Code != 200 {
		t.Fatalf("seed legacy: %d", res.Code)
	}
	_ = os.Remove(filepath.Join(s.Store.Root, "cache", docLegacy.ID, "speech", speechManifestFile))

	getSummary := func() map[string]speechCacheDocumentSummary {
		w := request(t, s, http.MethodGet, "/api/speech/cache", nil)
		if w.Code != 200 {
			t.Fatalf("GET /api/speech/cache: %d %s", w.Code, w.Body.String())
		}
		var sum speechCacheLibrarySummary
		if err := json.Unmarshal(w.Body.Bytes(), &sum); err != nil {
			t.Fatal(err)
		}
		byID := make(map[string]speechCacheDocumentSummary, len(sum.Documents))
		for _, item := range sum.Documents {
			byID[item.DocumentID] = item
		}
		return byID
	}

	m := getSummary()
	if !m[docFull.ID].ReadyForActiveConfig || len(m[docFull.ID].ReadyScopes) != 1 || m[docFull.ID].ReadyScopes[0] != "translation" {
		t.Fatalf("full doc not marked ready: %+v", m[docFull.ID])
	}
	if m[docPartial.ID].ReadyForActiveConfig || len(m[docPartial.ID].Entries) != 1 || m[docPartial.ID].Entries[0].Complete {
		t.Fatalf("partial doc falsely marked ready: %+v", m[docPartial.ID])
	}
	if !m[docLegacy.ID].Unverified || m[docLegacy.ID].ReadyForActiveConfig || m[docLegacy.ID].CacheFiles != 1 {
		t.Fatalf("legacy cache not marked unverified: %+v", m[docLegacy.ID])
	}
	// Never-opened, never-played document must have empty lastActivityAt.
	if m[docFull.ID].LastActivityAt != "" {
		t.Fatalf("unopened doc should have empty lastActivityAt, got %q", m[docFull.ID].LastActivityAt)
	}
	// Playing from cache updates lastPlayedAt / lastActivityAt.
	if hit := speechCacheCall(t, s, cfgA, docFull.ID, "句一。"); hit.Code != 200 || hit.Header().Get("X-NeoRead-Speech-Cache") != "hit" {
		t.Fatalf("expected cache hit: %d", hit.Code)
	}
	m = getSummary()
	if m[docFull.ID].LastPlayedAt == "" || m[docFull.ID].LastActivityAt == "" {
		t.Fatalf("cache playback did not update lastPlayedAt: %+v", m[docFull.ID])
	}

	// Switch voice -> readyForActiveConfig turns false; switch back -> restored true.
	cfgB := saveSpeech(t, s, speechConfig{
		Provider: cfgA.Provider,
		BaseURL:  cfgA.BaseURL,
		Model:    cfgA.Model,
		Voice:    "Ryan",
		Revision: cfgA.Revision,
	}, nil)
	if getSummary()[docFull.ID].ReadyForActiveConfig {
		t.Fatal("readyForActiveConfig stayed true after voice switch")
	}
	_ = saveSpeech(t, s, speechConfig{
		Provider: cfgA.Provider,
		BaseURL:  cfgA.BaseURL,
		Model:    cfgA.Model,
		Voice:    "Vivian",
		Revision: cfgB.Revision,
	}, nil)
	if !getSummary()[docFull.ID].ReadyForActiveConfig {
		t.Fatal("readyForActiveConfig did not restore when switching back to original voice")
	}

	// Deleting a single cached sentence file must immediately invalidate verified/ready.
	missingKey := speechCacheKey(cfgA, "句二。")
	if err := os.Remove(filepath.Join(s.Store.Root, "cache", docFull.ID, "speech", missingKey+".mp3")); err != nil {
		t.Fatal(err)
	}
	afterMissing := getSummary()[docFull.ID]
	if afterMissing.ReadyForActiveConfig || afterMissing.Entries[0].Verified {
		t.Fatalf("missing single audio file still reported ready/verified: %+v", afterMissing)
	}

	// Trashing document must preserve speech cache; permanent delete removes it.
	if w := request(t, s, http.MethodPost, "/api/documents/"+docLegacy.ID+"/trash", nil); w.Code != 200 {
		t.Fatalf("trash legacy: %d", w.Code)
	}
	trashedSummary := getSummary()[docLegacy.ID]
	if !trashedSummary.Trashed || trashedSummary.CacheFiles != 1 {
		t.Fatalf("trashing cleared cache unexpectedly: %+v", trashedSummary)
	}
	if w := request(t, s, http.MethodDelete, "/api/documents/"+docLegacy.ID, nil); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if _, err := os.Lstat(filepath.Join(s.Store.Root, "cache", docLegacy.ID, "speech")); !os.IsNotExist(err) {
		t.Fatalf("speech cache survived purge: %v", err)
	}
}

func TestSpeechCacheBatchAndScopedDelete(t *testing.T) {
	s := testServer(t)
	docScoped := speechCacheDocNamed(t, s, "scoped-paper")
	docPlaying := speechCacheDocNamed(t, s, "playing-paper")
	docDownloading := speechCacheDocNamed(t, s, "downloading-paper")

	dlStarted := make(chan struct{})
	dlRelease := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Input == "hold-download" {
			close(dlStarted)
			<-dlRelease
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-batch-" + body.Input))
	}))
	defer upstream.Close()

	cfgA := speechCacheConfig(t, s, upstream.URL+"/v1", "qwen3-tts-0.6b", "Vivian", nil)
	// Seed translation + both scopes (sharing sentence "共享句。") on docScoped with Voice A,
	// plus another voice (Voice B) on docScoped.
	if w := speechCacheStartPrefetch(t, s, docScoped, cfgA, "translation", []string{"共享句。", "仅译文。"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSpeechPrefetch(t, s, docScoped.ID, "completed")
	if w := speechCacheStartPrefetch(t, s, docScoped, cfgA, "both", []string{"共享句。", "仅原文。"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSpeechPrefetch(t, s, docScoped.ID, "completed")

	cfgB := saveSpeech(t, s, speechConfig{
		Provider: cfgA.Provider,
		BaseURL:  cfgA.BaseURL,
		Model:    cfgA.Model,
		Voice:    "Ryan",
		Revision: cfgA.Revision,
	}, nil)
	if w := speechCacheStartPrefetch(t, s, docScoped, cfgB, "source", []string{"Ryan only."}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSpeechPrefetch(t, s, docScoped.ID, "completed")

	// Seed docPlaying and start active download on docDownloading.
	if w := speechCacheStartPrefetch(t, s, docPlaying, cfgB, "translation", []string{"播放中句。"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSpeechPrefetch(t, s, docPlaying.ID, "completed")
	if w := speechCacheStartPrefetch(t, s, docDownloading, cfgB, "translation", []string{"hold-download"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	<-dlStarted
	defer close(dlRelease)

	// Batch delete: scoped delete of Voice A "translation" on docScoped + full delete on docPlaying (playing) + full delete on docDownloading (downloading).
	cfgAKey := speechConfigKey(cfgA)
	payload, _ := json.Marshal(struct {
		Targets            []speechCacheDeleteTarget `json:"targets"`
		PlayingDocumentIDs []string                  `json:"playingDocumentIds"`
	}{
		Targets: []speechCacheDeleteTarget{
			{DocumentID: docScoped.ID, ConfigKey: cfgAKey, Scope: "translation"},
			{DocumentID: docPlaying.ID},
			{DocumentID: docDownloading.ID},
		},
		PlayingDocumentIDs: []string{docPlaying.ID},
	})
	rec := request(t, s, http.MethodPost, "/api/speech/cache/delete", bytes.NewReader(payload))
	var res speechCacheBatchDeleteResult
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &res) != nil {
		t.Fatalf("batch delete failed: %d %s", rec.Code, rec.Body.String())
	}
	if res.DeletedCount != 1 || len(res.Failed) != 2 {
		t.Fatalf("unexpected batch delete summary: %+v", res)
	}
	reasons := map[string]string{}
	for _, f := range res.Failed {
		reasons[f.DocumentID] = f.ReasonCode
	}
	if reasons[docPlaying.ID] != "playing" || reasons[docDownloading.ID] != "downloading" {
		t.Fatalf("wrong skip reasons: %+v", res.Failed)
	}

	// Verify scoped delete removed "仅译文。", kept shared "共享句。", kept Voice A "both", kept Voice B "Ryan only.", and kept original document intact.
	if s.hasSpeechCache(docScoped.ID, speechCacheKey(cfgA, "仅译文。")) {
		t.Fatal("deleted scope unique clip still exists")
	}
	if !s.hasSpeechCache(docScoped.ID, speechCacheKey(cfgA, "共享句。")) {
		t.Fatal("shared clip referenced by another scope was erroneously deleted")
	}
	if !s.hasSpeechCache(docScoped.ID, speechCacheKey(cfgB, "Ryan only.")) {
		t.Fatal("other voice clip was erroneously deleted")
	}
	if _, err := s.Store.Document(docScoped.ID); err != nil {
		t.Fatalf("original document affected by cache delete: %v", err)
	}
	// Playing document's cache must remain untouched.
	if !s.hasSpeechCache(docPlaying.ID, speechCacheKey(cfgB, "播放中句。")) {
		t.Fatal("playing document cache was deleted")
	}
}

func TestSpeechPreviewDraftVoiceIsolationAndNoCache(t *testing.T) {
	s := testServer(t)
	d := speechCacheDocNamed(t, s, "preview-isolation")
	var lastVoice, lastAuth, lastInput atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Voice string `json:"voice"`
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		lastVoice.Store(body.Voice)
		lastAuth.Store(r.Header.Get("Authorization"))
		lastInput.Store(body.Input)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-preview-" + body.Voice))
	}))
	defer upstream.Close()

	secret := "saved-preview-key"
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "qwen3-tts-0.6b", "Vivian", &secret)

	// Preview an unsaved voice (Ryan) without saving -> uses saved key on matching endpoint,
	// does not mutate saved config, and writes nothing to disk cache.
	previewBody := fmt.Sprintf(`{"provider":"openai","baseUrl":%q,"model":"qwen3-tts-0.6b","voice":"Ryan","revision":%q,"text":"Hello, preview."}`, cfg.BaseURL, cfg.Revision)
	rec := request(t, s, http.MethodPost, "/api/speech/preview", strings.NewReader(previewBody))
	if rec.Code != 200 || rec.Body.String() != "ID3-preview-Ryan" {
		t.Fatalf("preview failed: %d %s", rec.Code, rec.Body.String())
	}
	if lastVoice.Load() != "Ryan" || lastAuth.Load() != "Bearer saved-preview-key" || lastInput.Load() != "Hello, preview." {
		t.Fatalf("unexpected upstream preview request: voice=%v auth=%v input=%v", lastVoice.Load(), lastAuth.Load(), lastInput.Load())
	}
	savedNow, err := s.loadSpeechConfig()
	if err != nil || savedNow.Voice != "Vivian" || savedNow.Revision != cfg.Revision {
		t.Fatalf("preview mutated saved config: %+v err=%v", savedNow, err)
	}
	if s.hasSpeechCache(d.ID, speechCacheKey(speechConfig{Provider: "openai", BaseURL: cfg.BaseURL, Model: "qwen3-tts-0.6b", Voice: "Ryan"}, "Hello, preview.")) {
		t.Fatal("preview unexpectedly wrote to disk cache")
	}

	// Changing baseUrl must NOT inherit saved key from the previous endpoint.
	otherUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-other-host"))
	}))
	defer otherUpstream.Close()
	otherBody := fmt.Sprintf(`{"provider":"openai","baseUrl":%q,"model":"qwen3-tts-0.6b","voice":"Serena","revision":%q}`, otherUpstream.URL+"/v1", cfg.Revision)
	otherRec := request(t, s, http.MethodPost, "/api/speech/preview", strings.NewReader(otherBody))
	if otherRec.Code != 200 || lastAuth.Load() != "" {
		t.Fatalf("saved key leaked to different preview endpoint: code=%d auth=%v", otherRec.Code, lastAuth.Load())
	}

	// Stale revision -> 409; oversized preview text -> 400.
	staleBody := fmt.Sprintf(`{"provider":"openai","baseUrl":%q,"model":"qwen3-tts-0.6b","voice":"Ryan","revision":"stale"}`, cfg.BaseURL)
	if stale := request(t, s, http.MethodPost, "/api/speech/preview", strings.NewReader(staleBody)); stale.Code != 409 || !strings.Contains(stale.Body.String(), `"code":"speech_config_conflict"`) {
		t.Fatalf("expected 409 conflict on stale preview revision: %d %s", stale.Code, stale.Body.String())
	}
	tooLong := fmt.Sprintf(`{"provider":"openai","baseUrl":%q,"model":"qwen3-tts-0.6b","voice":"Ryan","revision":%q,"text":%q}`, cfg.BaseURL, cfg.Revision, strings.Repeat("字", 201))
	if bad := request(t, s, http.MethodPost, "/api/speech/preview", strings.NewReader(tooLong)); bad.Code != 400 {
		t.Fatalf("accepted >200 rune preview text: %d %s", bad.Code, bad.Body.String())
	}
}

func waitSpeechPool(t *testing.T, pool *speechServicePool, used, high, low int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		pool.mu.Lock()
		u, h, l := pool.inUse, len(pool.high), len(pool.low)
		pool.mu.Unlock()
		if u == used && h == high && l == low {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pool used/high/low = %d/%d/%d, want %d/%d/%d", u, h, l, used, high, low)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSpeechServicePoolSharedPromotionAndCancellation(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-live"))
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
	pool := s.speechPoolFor(cfg)
	if s.speechPoolFor(speechConfig{Provider: "openai", BaseURL: "http://127.0.0.1:8000/v1"}).limit != 2 || s.speechPoolFor(speechConfig{Provider: "kokoro", BaseURL: "http://127.0.0.1:8000/v1"}).limit != 1 {
		t.Fatal("incorrect service pool limits")
	}
	for i := 0; i < 2; i++ {
		if !pool.acquire(t.Context(), speechPriorityLow) {
			t.Fatal("acquire")
		}
	}
	if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"shared"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSpeechPool(t, pool, 2, 0, 1)
	live := speechRequestAsync(s, t.Context(), speechCacheInput(t, cfg, d.ID, "shared"))
	waitSpeechPool(t, pool, 2, 1, 0)
	pool.release()
	if w := <-live; w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSpeechPrefetch(t, s, d.ID, "completed")
	waitSpeechPool(t, pool, 1, 0, 0)
	pool.release()
	for i := 0; i < 30; i++ {
		p := &speechServicePool{limit: 1}
		p.acquire(t.Context(), speechPriorityLow)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if p.acquire(ctx, speechPriorityHigh) {
				p.release()
			}
		}()
		waitSpeechPool(t, p, 1, 1, 0)
		cancel()
		p.release()
		<-done
		waitSpeechPool(t, p, 0, 0, 0)
	}
}

func TestSpeechCancelJoinsOnlyUnsharedFlight(t *testing.T) {
	for _, mode := range []string{"last", "shared", "request_canceled"} {
		t.Run(mode, func(t *testing.T) {
			s := testServer(t)
			d := speechCacheDoc(t, s)
			cfg := speechCacheConfig(t, s, "http://127.0.0.1:8000/v1", "model", "voice", nil)
			entered := make(chan context.Context, 1)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			old := speechClient.Transport
			speechClient.Transport = apiRoundTripper(func(r *http.Request) (*http.Response, error) {
				entered <- r.Context()
				<-release
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"audio/mpeg"}}, Body: io.NopCloser(strings.NewReader("ID3-shared"))}, nil
			})
			defer func() { unblock(); s.Close(); speechClient.Transport = old }()
			if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"shared"}); w.Code != 200 {
				t.Fatal(w.Body.String())
			}
			var upstream context.Context
			select {
			case upstream = <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("not started")
			}
			s.speechCache.mu.Lock()
			flight := s.speechCache.flights[d.ID+":"+speechCacheKey(cfg, "shared")]
			s.speechCache.mu.Unlock()
			var live <-chan *httptest.ResponseRecorder
			if mode == "shared" {
				live = speechRequestAsync(s, t.Context(), speechCacheInput(t, cfg, d.ID, "shared"))
				waitSpeechFlightWaiters(t, s, d.ID, 2)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				r := httptest.NewRequestWithContext(ctx, http.MethodDelete, "http://127.0.0.1:17840/api/documents/"+d.ID+"/speech/prefetch", nil)
				r.Header.Set("Authorization", "Bearer test-secret")
				w := httptest.NewRecorder()
				s.Handler().ServeHTTP(w, r)
				done <- w
			}()
			if mode != "shared" {
				select {
				case <-upstream.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("upstream not canceled")
				}
				select {
				case <-done:
					t.Fatal("cancel returned before blocked synthesis exited")
				case <-time.After(50 * time.Millisecond):
				}
				if mode == "request_canceled" {
					cancel()
				} else {
					unblock()
				}
			}
			select {
			case w := <-done:
				if mode != "request_canceled" && (w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"canceled"`)) {
					t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cancel stuck")
			}
			if mode == "last" {
				select {
				case <-flight.done:
				default:
					t.Fatal("flight still registered")
				}
			}
			if mode == "shared" {
				if upstream.Err() != nil {
					t.Fatal("shared playback canceled")
				}
				unblock()
				if w := <-live; w.Code != 200 || w.Body.String() != "ID3-shared" {
					t.Fatalf("live response: %d %s", w.Code, w.Body.String())
				}
			}
			unblock()
			waitSpeechPrefetch(t, s, d.ID, "canceled")
			summary, err := s.speechCacheLibrarySummary(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, doc := range summary.Documents {
				if doc.ReadyForActiveConfig || len(doc.Entries) > 0 {
					t.Fatal("canceled job published a manifest")
				}
			}
		})
	}
}

func TestSpeechBatchValidatesBeforeDeletingAndRejectsUnsafeManifest(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	original, err := os.ReadFile(s.Store.File(d))
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-audio"))
	}))
	defer upstream.Close()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
	for _, scope := range []string{"source", "translation"} {
		if w := speechCacheStartPrefetch(t, s, d, cfg, scope, []string{scope}); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		waitSpeechPrefetch(t, s, d.ID, "completed")
	}
	dir, err := s.speechCacheDirectory(d.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, speechManifestFile)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("manifest permissions")
	}
	const endpoint = "/api/speech/cache/delete"
	for _, bad := range []string{`"configKey":""`, `"scope":null`, `"configKey":null,"scope":null`, `"configKey":"","scope":""`, `"configKey":"../bad","scope":"source"`, `"scope":"source"`, `"configKey":false`} {
		body := fmt.Sprintf(`{"targets":[{"documentId":%q},{"documentId":%q,%s}]}`, d.ID, d.ID, bad)
		if w := request(t, s, http.MethodPost, endpoint, strings.NewReader(body)); w.Code != 400 {
			t.Fatalf("%s accepted: %d", bad, w.Code)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) || !s.hasSpeechCache(d.ID, speechCacheKey(cfg, "source")) {
			t.Fatalf("first target changed on invalid batch: %s", bad)
		}
	}
	outside := filepath.Join(filepath.Dir(dir), "guard.mp3")
	if err := os.WriteFile(outside, []byte("guard"), 0600); err != nil {
		t.Fatal(err)
	}
	manifest, ok := readSpeechManifestFromDir(dir)
	if !ok {
		t.Fatal("missing manifest")
	}
	key := speechConfigKey(cfg)
	entryID := speechManifestEntryID(key, "source")
	entry := manifest.Entries[entryID]
	entry.Keys = append(entry.Keys, "../guard", speechCacheKey(cfg, "translation"))
	manifest.Entries[entryID] = entry
	if err := writeSpeechManifestToDir(dir, manifest, os.Rename); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"targets":[{"documentId":%q,"configKey":%q,"scope":"source"}]}`, d.ID, key)
	if w := request(t, s, http.MethodPost, endpoint, strings.NewReader(body)); w.Code != 200 || !strings.Contains(w.Body.String(), `"reasonCode":"invalid_manifest"`) {
		t.Fatalf("unsafe key: %s", w.Body.String())
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "guard" || !s.hasSpeechCache(d.ID, speechCacheKey(cfg, "translation")) || !s.hasSpeechCache(d.ID, speechCacheKey(cfg, "source")) {
		t.Fatal("unsafe entry removed files")
	}
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, speechCacheKey(cfg, "source")+".mp3")
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, target); err != nil {
		t.Fatal(err)
	}
	if w := request(t, s, http.MethodPost, endpoint, strings.NewReader(body)); w.Code != 200 || !strings.Contains(w.Body.String(), `"reasonCode":"io_error"`) {
		t.Fatal("symlink accepted")
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "guard" {
		t.Fatal("followed symlink")
	}
	body = fmt.Sprintf(`{"targets":[{"documentId":%q}]}`, d.ID)
	w := request(t, s, http.MethodPost, endpoint, strings.NewReader(body))
	var result speechCacheBatchDeleteResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Failed == nil || len(result.Failed) != 0 || result.DeletedCount != 1 || result.RemovedBytes <= 0 {
		t.Fatal(w.Body.String())
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("cache remains")
	}
	doc, err := s.Store.Document(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(s.Store.File(doc)); err != nil || !bytes.Equal(b, original) {
		t.Fatal("source document changed")
	}
}

func TestSpeechBatchSkipsActiveFlightAndFailedJobIsNotReady(t *testing.T) {
	s := testServer(t)
	live := speechCacheDocNamed(t, s, "active")
	failed := speechCacheDocNamed(t, s, "failed")
	entered, release := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data struct{ Input string }
		_ = json.NewDecoder(r.Body).Decode(&data)
		switch data.Input {
		case "busy":
			close(entered)
			<-release
		case "fail":
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-audio"))
	}))
	defer upstream.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "model", "voice", nil)
	if w := speechCacheCall(t, s, cfg, failed.ID, "existing"); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := speechCacheStartPrefetch(t, s, failed, cfg, "source", []string{"existing", "fail"}); w.Code != 200 {
		t.Fatal(w.Code)
	}
	waitSpeechPrefetch(t, s, failed.ID, "failed")
	summary, err := s.speechCacheLibrarySummary(t.Context())
	if err != nil || len(summary.Documents) != 1 || summary.Documents[0].ReadyForActiveConfig || len(summary.Documents[0].Entries) != 0 {
		t.Fatalf("failed job: %+v %v", summary, err)
	}
	done := speechRequestAsync(s, t.Context(), speechCacheInput(t, cfg, live.ID, "busy"))
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("not started")
	}
	body := fmt.Sprintf(`{"targets":[{"documentId":%q},{"documentId":%q}]}`, live.ID, failed.ID)
	w := request(t, s, http.MethodPost, "/api/speech/cache/delete", strings.NewReader(body))
	var result speechCacheBatchDeleteResult
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Failed) != 1 || result.Failed[0].ReasonCode != "downloading" || result.Failed[0].DocumentID != live.ID || result.DeletedCount != 1 || s.hasSpeechCache(failed.ID, speechCacheKey(cfg, "existing")) {
		t.Fatal(w.Body.String())
	}
	unblock()
	if w := <-done; w.Code != 200 {
		t.Fatal(w.Code)
	}
}

func TestSpeechCancelAtManifestCommit(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	cfg := speechCacheConfig(t, s, "http://127.0.0.1:8000/v1", "model", "voice", nil)
	if err := s.writeSpeechCache(t.Context(), d.ID, speechCacheKey(cfg, "cached"), 0, []byte("ID3-test"), "audio/mpeg"); err != nil {
		t.Fatal(err)
	}
	docIO := s.speechDocIO(d.ID)
	docIO.manifest.Lock()
	release := sync.OnceFunc(docIO.manifest.Unlock)
	defer release()
	if w := speechCacheStartPrefetch(t, s, d, cfg, "source", []string{"cached"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.speechCache.mu.Lock()
		job := s.speechCache.jobs[d.ID]
		complete := job.completed == job.total
		s.speechCache.mu.Unlock()
		if complete {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not reach commit")
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.cancelSpeechPrefetchJob(ctx, d.ID, "user", "")
	release()
	waitSpeechPrefetch(t, s, d.ID, "canceled")
	summary, err := s.speechCacheLibrarySummary(t.Context())
	if err != nil || len(summary.Documents) != 1 || summary.Documents[0].ReadyForActiveConfig || len(summary.Documents[0].Entries) != 0 {
		t.Fatalf("canceled during commit: %+v %v", summary, err)
	}
}

func TestSpeechExplicitProvidersAreIndependent(t *testing.T) {
	s := testServer(t)
	docA := speechCacheDocNamed(t, s, "qwen")
	docB := speechCacheDocNamed(t, s, "fish")
	type service struct {
		entered chan struct{}
		release chan struct{}
		calls   atomic.Int32
	}
	makeService := func(provider, path, token string) (*httptest.Server, *service) {
		svc := &service{entered: make(chan struct{}), release: make(chan struct{})}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if r.URL.Path != path || r.Header.Get("Authorization") != "Bearer "+token || (provider == "fish" && body["reference_id"] != "ref") || (provider == "openai" && body["voice"] != "Vivian") {
				t.Errorf("wrong request for %s", provider)
			}
			if svc.calls.Add(1) == 1 {
				close(svc.entered)
			}
			select {
			case <-svc.release:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "audio/mpeg")
			_, _ = w.Write([]byte("ID3-" + provider))
		}))
		return server, svc
	}
	fishServer, fish := makeService("fish", "/v1/tts", "fish-key")
	defer fishServer.Close()
	qwenServer, qwen := makeService("openai", "/v1/audio/speech", "qwen-key")
	defer qwenServer.Close()
	releaseFish := sync.OnceFunc(func() { close(fish.release) })
	releaseQwen := sync.OnceFunc(func() { close(qwen.release) })
	defer releaseFish()
	defer releaseQwen()
	fishKey, qwenKey := "fish-key", "qwen-key"
	f := saveSpeech(t, s, speechConfig{Provider: "fish", BaseURL: fishServer.URL, Model: "s3", Voice: "ref"}, &fishKey)
	q := saveSpeech(t, s, speechConfig{Provider: "openai", BaseURL: qwenServer.URL + "/v1", Model: "qwen", Voice: "Vivian", Revision: f.Revision}, &qwenKey)
	call := func(d Document, provider, revision, text string, check bool) *httptest.ResponseRecorder {
		body := map[string]any{"provider": provider, "revision": revision, "texts": []string{text}}
		endpoint := "prefetch"
		if check {
			endpoint = "cache/check"
		} else {
			body["scope"] = "source"
		}
		raw, _ := json.Marshal(body)
		return request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/"+endpoint, bytes.NewReader(raw))
	}
	for _, check := range []bool{true, false} {
		if w := call(docA, "fish", f.Revision, "same", check); w.Code != 409 {
			t.Fatal("stale revision accepted")
		}
		if w := call(docA, "kokoro", q.Revision, "same", check); w.Code != 400 {
			t.Fatal("missing profile silently fell back")
		}
	}
	for _, tc := range []struct {
		d        Document
		provider string
		svc      *service
	}{{docA, "openai", qwen}, {docB, "fish", fish}} {
		if w := call(tc.d, tc.provider, q.Revision, "same", false); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		select {
		case <-tc.svc.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("missing service", tc.provider)
		}
	}
	// A third document omits provider and must keep using the original Qwen profile.
	implicit := speechCacheDocNamed(t, s, "implicit")
	if w := speechCacheStartPrefetch(t, s, implicit, q, "source", []string{"one", "two", "three"}); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSpeechPool(t, s.speechPoolFor(q), 2, 0, 1)
	saved, err := s.loadSpeechConfig()
	if err != nil || saved.speechConfig != q {
		t.Fatal("document selection changed global settings")
	}
	sum, err := s.speechCacheLibrarySummary(t.Context())
	if err != nil || len(sum.Documents) != 3 || !sum.Documents[0].Running || !sum.Documents[1].Running || !sum.Documents[2].Running {
		t.Fatal("running documents absent")
	}
	// Selecting the saved Fish profile must not cancel either explicit request.
	f.Revision = q.Revision
	f = saveSpeech(t, s, f, nil)
	for _, doc := range []Document{docA, docB} {
		if status := s.speechPrefetchStatusFor(doc.ID); status.State != "running" {
			t.Fatal(status)
		}
	}
	// Removing only the Fish key stops Fish. Local checks still work.
	empty := ""
	f = saveSpeech(t, s, f, &empty)
	stopped := waitSpeechPrefetch(t, s, docB.ID, "failed")
	if stopped.Provider != "fish" || stopped.Completed != 0 || stopped.Error == "" || fish.calls.Load() != 1 {
		t.Fatal(stopped)
	}
	if w := call(docB, "fish", f.Revision, "same", true); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := call(docB, "fish", f.Revision, "same", false); w.Code != 400 {
		t.Fatal("missing Fish key accepted")
	}
	if state := s.speechPrefetchStatusFor(docA.ID); state.State != "running" {
		t.Fatal(state)
	}
	f = saveSpeech(t, s, f, &fishKey)
	releaseFish()
	if w := call(docB, "fish", f.Revision, "same", false); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	b := waitSpeechPrefetch(t, s, docB.ID, "completed")
	if b.Provider != "fish" || b.Synthesized != 1 || b.Completed != 1 || b.Cached != 0 || fish.calls.Load() != 2 {
		t.Fatal(b)
	}
	releaseQwen()
	implicitStatus := waitSpeechPrefetch(t, s, implicit.ID, "completed")
	if implicitStatus.Provider != "openai" || implicitStatus.Synthesized != 3 || implicitStatus.Completed != 3 {
		t.Fatal(implicitStatus)
	}
	a := waitSpeechPrefetch(t, s, docA.ID, "completed")
	if a.Provider != "openai" || a.Completed != 1 || a.Synthesized != 1 || a.Cached != 0 || qwen.calls.Load() != 4 {
		t.Fatal(a)
	}
	for _, tc := range []struct {
		provider string
		cached   int
	}{{"openai", 1}, {"fish", 0}} {
		w := call(docA, tc.provider, f.Revision, "same", true)
		if w.Code != 200 || !strings.Contains(w.Body.String(), fmt.Sprintf(`"cached":%d`, tc.cached)) {
			t.Fatal(w.Body.String())
		}
	}
	sum, err = s.speechCacheLibrarySummary(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range sum.Documents {
		if !doc.ReadyAnyConfig || doc.ReadyForActiveConfig != (doc.DocumentID == docB.ID) || doc.DocumentID == docA.ID && (doc.ReadyProvider != "openai" || doc.ReadyModel != "qwen" || doc.ReadyVoice != "Vivian") {
			t.Fatalf("ready: %+v", doc)
		}
	}

	if got := speechCacheCall(t, s, f, docA.ID, "same"); got.Code != 200 || got.Body.String() != "ID3-openai" || got.Header().Get("X-NeoRead-Speech-Cache") != "hit" || fish.calls.Load() != 2 || qwen.calls.Load() != 4 {
		t.Fatal("cross-provider cache hit failed")
	}
}

func TestSpeechPreferredSourcePlaybackAndSummary(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct{ Voice string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-" + body.Voice))
	}))
	defer upstream.Close()
	var cfg speechConfig
	selectVoice := func(voice string) speechConfig {
		cfg = saveSpeech(t, s, speechConfig{Provider: "openai", BaseURL: upstream.URL + "/v1", Model: "model-" + voice, Voice: voice, Revision: cfg.Revision}, nil)
		return cfg
	}
	prefetch := func(scope string, complete bool, texts ...string) {
		raw, _ := json.Marshal(map[string]any{"texts": texts, "revision": cfg.Revision, "completeDocument": complete, "scope": scope})
		if w := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/prefetch", bytes.NewReader(raw)); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		waitSpeechPrefetch(t, s, d.ID, "completed")
	}
	a := selectVoice("A")
	prefetch("source", true, "shared", "a-only", "shared")
	prefetch("translation", true, "shared")
	b := selectVoice("B")
	prefetch("both", true, "shared")
	selectVoice("C")
	prefetch("source", false, "shared", "partial")
	dir, err := s.speechCacheDirectory(d.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	read := func() speechCacheManifest {
		m, ok := readSpeechManifestFromDir(dir)
		if !ok {
			t.Fatal("missing manifest")
		}
		return m
	}
	m := read()
	if m.PreferredConfigKey != speechConfigKey(b) {
		t.Fatal("partial download changed preference")
	}
	aKey, bKey := speechConfigKey(a), speechConfigKey(b)
	aSource := m.Entries[speechManifestEntryID(aKey, "source")]
	if aSource.SentenceCount != 2 || len(aSource.Keys) != 2 || aSource.TextDigest != speechKeysDigest(aSource.Keys) {
		t.Fatal("missing deduplication")
	}
	checkSummary := func(voice, scopes, completed string, active bool) {
		t.Helper()
		sum, err := s.speechCacheLibrarySummary(t.Context())
		if err != nil || len(sum.Documents) != 1 {
			t.Fatal(err)
		}
		doc := sum.Documents[0]
		if !doc.ReadyAnyConfig || doc.ReadyForActiveConfig != active || doc.ReadyProvider != "openai" || doc.ReadyModel != "model-"+voice || doc.ReadyVoice != voice || strings.Join(doc.ReadyScopes, ",") != scopes || doc.ReadyCompletedAt != completed {
			t.Fatalf("inconsistent display: %+v", doc)
		}
	}
	play := func(text, voice string, hit bool) {
		t.Helper()
		before := calls.Load()
		w := speechCacheCall(t, s, cfg, d.ID, text)
		if w.Code != 200 || w.Body.String() != "ID3-"+voice || (w.Header().Get("X-NeoRead-Speech-Cache") == "hit") != hit || (calls.Load() == before) != hit {
			t.Fatalf("play %q expected %s hit %t: %d %s", text, voice, hit, w.Code, w.Body.String())
		}
	}
	aTime := m.Entries[speechManifestEntryID(aKey, "translation")].CompletedAt
	bTime := m.Entries[speechManifestEntryID(bKey, "both")].CompletedAt
	checkSummary("B", "both", bTime, false)
	play("shared", "C", true) // active cached clip takes precedence even on an incomplete document
	selectVoice("A")
	checkSummary("A", "source,translation", aTime, true)
	play("shared", "A", true)
	selectVoice("D")
	play("shared", "B", true)
	play("a-only", "A", true)
	play("partial", "D", false)
	// Force an older preferred source to distinguish preference from newest.
	m = read()
	m.PreferredConfigKey = aKey
	if err := writeSpeechManifestToDir(dir, m, os.Rename); err != nil {
		t.Fatal(err)
	}
	checkSummary("A", "source,translation", aTime, false)
	play("shared", "A", true)
	// Same-length damage passes the cheap scan but must fail the playback hash.
	path := filepath.Join(dir, speechCacheKey(a, "shared")+".mp3")
	if err := os.WriteFile(path, []byte("ID3-X"), 0600); err != nil {
		t.Fatal(err)
	}
	play("shared", "B", true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	checkSummary("B", "both", bTime, false)
	for _, scope := range []string{"source", "translation"} {
		body := fmt.Sprintf(`{"targets":[{"documentId":%q,"configKey":%q,"scope":%q}]}`, d.ID, aKey, scope)
		if w := request(t, s, http.MethodPost, "/api/speech/cache/delete", strings.NewReader(body)); w.Code != 200 || !strings.Contains(w.Body.String(), `"failed":[]`) {
			t.Fatal(w.Body.String())
		}
	}
	if read().PreferredConfigKey != bKey {
		t.Fatal("deleted preference did not fall back")
	}
	play("shared", "B", true)
	saved, err := s.loadSpeechConfig()
	if err != nil || saved.speechConfig != cfg {
		t.Fatal("fallback changed global profile")
	}
	before := calls.Load()
	body := fmt.Sprintf(`{"documentId":%q,"revision":%q,"text":"shared","bypassCache":true}`, d.ID, cfg.Revision)
	if w := request(t, s, http.MethodPost, "/api/speech", strings.NewReader(body)); w.Code != 200 || w.Body.String() != "ID3-D" || calls.Load() != before+1 || w.Header().Get("X-NeoRead-Speech-Cache") != "miss" {
		t.Fatal("bypass used a foreign source")
	}
	play("shared", "D", true)
	if w := speechCacheCall(t, s, cfg, "", "shared"); w.Code != 200 || w.Body.String() != "ID3-D" || calls.Load() != before+2 {
		t.Fatal("preview used document cache")
	}
}

func TestSpeechPrefetchResumeAcrossModelSwitchAndOfflinePlayback(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	var offline atomic.Bool
	var upstreamModels sync.Map
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			t.Errorf("unexpected upstream call while offline: %s", r.URL.Path)
			w.WriteHeader(500)
			return
		}
		calls.Add(1)
		model := r.Header.Get("model")
		var payload struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if model == "s3-pro" {
			w.WriteHeader(402)
			return
		}
		upstreamModels.Store(payload.Text, model)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-" + model + "-" + payload.Text))
	}))
	defer upstream.Close()

	fishKey := "fish-test-key"
	cfg := saveSpeech(t, s, speechConfig{
		Provider: "fish",
		BaseURL:  upstream.URL,
		Model:    "s3-pro",
		Voice:    "voice-test",
	}, &fishKey)

	texts := []string{"第一句。", "第二句。", "第三句。", "第四句。"}
	// Simulate legacy partial cache written by s3-pro WITHOUT manifest.json.
	for _, text := range texts[:2] {
		key := speechCacheKey(cfg, text)
		if err := s.writeSpeechCache(t.Context(), d.ID, key, 0, []byte("ID3-s3-pro-"+text), "audio/mpeg"); err != nil {
			t.Fatal(err)
		}
	}

	// Verify 402 maps to a clear balance error rather than config error.
	if w := speechCacheStartPrefetch(t, s, d, cfg, "translation", texts); w.Code != 200 {
		t.Fatalf("start s3-pro prefetch: %d %s", w.Code, w.Body.String())
	}
	failed := waitSpeechPrefetch(t, s, d.ID, "failed")
	if !strings.Contains(failed.Error, "余额不足") {
		t.Fatalf("expected 402 balance error, got %+v", failed)
	}

	// Switch only the model from s3-pro -> s3-pro-free (same provider/baseUrl/voice).
	cfg.Model = "s3-pro-free"
	cfg = saveSpeech(t, s, cfg, nil)

	// Check must recognize the 2 already-cached s3-pro sentences.
	checkRes := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, texts))
	if checkRes.Code != 200 {
		t.Fatalf("check cache after model switch: %d %s", checkRes.Code, checkRes.Body.String())
	}
	var checked struct {
		Total   int `json:"total"`
		Cached  int `json:"cached"`
		Missing int `json:"missing"`
	}
	if json.Unmarshal(checkRes.Body.Bytes(), &checked) != nil || checked.Total != 4 || checked.Cached != 2 || checked.Missing != 2 {
		t.Fatalf("expected 2/4 cached after model switch, got %+v", checked)
	}

	// Resume prefetch: must skip first 2 sentences and synthesize only the remaining 2.
	calls.Store(0)
	if w := speechCacheStartPrefetch(t, s, d, cfg, "translation", texts); w.Code != 200 {
		t.Fatalf("resume prefetch with s3-pro-free: %d %s", w.Code, w.Body.String())
	}
	done := waitSpeechPrefetch(t, s, d.ID, "completed")
	if done.Cached != 2 || done.Synthesized != 2 || done.Completed != 4 || calls.Load() != 2 {
		t.Fatalf("expected 2 reused + 2 synthesized, got status=%+v calls=%d", done, calls.Load())
	}
	if _, calledFirst := upstreamModels.Load(texts[0]); calledFirst {
		t.Fatal("re-synthesized already cached first sentence")
	}

	// Library summary must report complete & verified for active config.
	sumRes := request(t, s, http.MethodGet, "/api/speech/cache", nil)
	var sum speechCacheLibrarySummary
	if sumRes.Code != 200 || json.Unmarshal(sumRes.Body.Bytes(), &sum) != nil || len(sum.Documents) != 1 {
		t.Fatalf("summary: %d %s", sumRes.Code, sumRes.Body.String())
	}
	docSum := sum.Documents[0]
	if !docSum.ReadyForActiveConfig || !docSum.ReadyAnyConfig || docSum.CacheFiles != 4 || len(docSum.Entries) != 1 || !docSum.Entries[0].Verified || docSum.Entries[0].PresentFiles != 4 {
		t.Fatalf("unexpected summary after model-resume prefetch: %+v", docSum)
	}

	// Go offline: all 4 sentences must play with 0 upstream calls using s3-pro-free.
	offline.Store(true)
	for i, text := range texts {
		w := speechCacheCall(t, s, cfg, d.ID, text)
		wantPrefix := "ID3-s3-pro-"
		if i >= 2 {
			wantPrefix = "ID3-s3-pro-free-"
		}
		if w.Code != 200 || w.Header().Get("X-NeoRead-Speech-Cache") != "hit" || w.Body.String() != wantPrefix+text {
			t.Fatalf("offline playback sentence %d failed: %d hit=%s body=%q", i, w.Code, w.Header().Get("X-NeoRead-Speech-Cache"), w.Body.String())
		}
	}

	// Switch global provider to another provider (openai) while still offline:
	// cross-source playback must ALSO find all 4 sentences (including reused s3-pro ones).
	otherCfg := saveSpeech(t, s, speechConfig{
		Provider: "openai",
		BaseURL:  "http://127.0.0.1:8000/v1",
		Model:    "qwen3-tts-0.6b",
		Voice:    "Vivian",
		Revision: cfg.Revision,
	}, nil)
	for i, text := range texts {
		w := speechCacheCall(t, s, otherCfg, d.ID, text)
		if w.Code != 200 || w.Header().Get("X-NeoRead-Speech-Cache") != "hit" {
			t.Fatalf("cross-provider offline playback sentence %d failed: %d %s", i, w.Code, w.Body.String())
		}
	}

	// Scoped delete of the s3-pro-free manifest entry must delete ALL 4 files (including reused s3-pro files).
	delBody := fmt.Sprintf(`{"targets":[{"documentId":%q,"configKey":%q,"scope":"translation"}]}`, d.ID, speechConfigKey(cfg))
	delRes := request(t, s, http.MethodPost, "/api/speech/cache/delete", strings.NewReader(delBody))
	var delOut speechCacheBatchDeleteResult
	if delRes.Code != 200 || json.Unmarshal(delRes.Body.Bytes(), &delOut) != nil || len(delOut.Failed) != 0 || delOut.RemovedFiles != 4 {
		t.Fatalf("scoped delete did not remove all 4 files cleanly: %d %s", delRes.Code, delRes.Body.String())
	}
	if _, err := s.speechCacheDirectory(d.ID, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty speech cache directory to be removed, err=%v", err)
	}
}

func TestSpeechPrefetchResumeCustomModelAndVoiceIsolation(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)
	var failThird atomic.Bool
	failThird.Store(true)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Model string `json:"model"`
			Input string `json:"input"`
			Voice string `json:"voice"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if failThird.Load() && payload.Input == "句三。" {
			w.WriteHeader(500)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-" + payload.Model + "-" + payload.Voice + "-" + payload.Input))
	}))
	defer upstream.Close()

	// Custom non-preset model fails partway through (no completed manifest entry yet).
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "qwen3-tts-0.6b", "Vivian", nil)
	texts := []string{"句一。", "句二。", "句三。"}
	if w := speechCacheStartPrefetch(t, s, d, cfg, "translation", texts); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	waitSpeechPrefetch(t, s, d.ID, "failed")

	// Switch to custom upgraded model (same provider, baseUrl, voice).
	failThird.Store(false)
	cfg.Model = "qwen3-tts-1.7b"
	cfg = saveSpeech(t, s, cfg, nil)

	checkRes := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, texts))
	var checked struct {
		Cached  int `json:"cached"`
		Missing int `json:"missing"`
	}
	if checkRes.Code != 200 || json.Unmarshal(checkRes.Body.Bytes(), &checked) != nil || checked.Cached == 0 || checked.Cached+checked.Missing != 3 {
		t.Fatalf("expected custom model to reuse prior partial sentences, got %+v", checked)
	}
	wantMissing := checked.Missing
	callsBefore := calls.Load()
	if w := speechCacheStartPrefetch(t, s, d, cfg, "translation", texts); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	done := waitSpeechPrefetch(t, s, d.ID, "completed")
	if done.Cached != checked.Cached || done.Synthesized != wantMissing || calls.Load()-callsBefore != int32(wantMissing) {
		t.Fatalf("custom model resume mismatch: status=%+v deltaCalls=%d", done, calls.Load()-callsBefore)
	}

	// Switching VOICE must NOT reuse Vivian's cache during check.
	cfg.Voice = "Ryan"
	cfg = saveSpeech(t, s, cfg, nil)
	voiceCheck := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/cache/check", speechCacheCheckBody(t, cfg.Revision, texts))
	var vc struct {
		Cached  int `json:"cached"`
		Missing int `json:"missing"`
	}
	if voiceCheck.Code != 200 || json.Unmarshal(voiceCheck.Body.Bytes(), &vc) != nil || vc.Cached != 0 || vc.Missing != 3 {
		t.Fatalf("voice change leaked prior voice cache: %+v", vc)
	}

	// bypassCache on Vivian with qwen3-tts-1.7b must bypass the reused 0.6b audio and write fresh 1.7b audio.
	cfg.Voice = "Vivian"
	cfg = saveSpeech(t, s, cfg, nil)
	bypassBody := fmt.Sprintf(`{"documentId":%q,"revision":%q,"text":%q,"bypassCache":true}`, d.ID, cfg.Revision, "句一。")
	bypassRes := request(t, s, http.MethodPost, "/api/speech", strings.NewReader(bypassBody))
	if bypassRes.Code != 200 || bypassRes.Header().Get("X-NeoRead-Speech-Cache") != "miss" || bypassRes.Body.String() != "ID3-qwen3-tts-1.7b-Vivian-句一。" {
		t.Fatalf("bypassCache did not overwrite with current model: %d hit=%s body=%q", bypassRes.Code, bypassRes.Header().Get("X-NeoRead-Speech-Cache"), bypassRes.Body.String())
	}
	// Subsequent read prefers the freshly synthesized 1.7b audio.
	freshRes := speechCacheCall(t, s, cfg, d.ID, "句一。")
	if freshRes.Code != 200 || freshRes.Header().Get("X-NeoRead-Speech-Cache") != "hit" || freshRes.Body.String() != "ID3-qwen3-tts-1.7b-Vivian-句一。" {
		t.Fatalf("exact current model audio not preferred: %d %q", freshRes.Code, freshRes.Body.String())
	}
}

func TestSpeechPlaybackAndStatusFollowDocumentSourceDuringAndAfterPrefetch(t *testing.T) {
	s := testServer(t)
	d := speechCacheDoc(t, s)

	var fishCalls atomic.Int32
	fishServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fishCalls.Add(1)
		w.WriteHeader(402)
	}))
	defer fishServer.Close()

	var qwenCalls atomic.Int32
	s1Done := make(chan struct{})
	s2Entered := make(chan struct{})
	releaseS2 := make(chan struct{})
	var s1Once, s2Once, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseS2) }) }
	defer release()
	var holdS2 atomic.Bool
	holdS2.Store(true)

	qwenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Input string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload.Input == "s2" && holdS2.Load() {
			s2Once.Do(func() { close(s2Entered) })
			select {
			case <-releaseS2:
			case <-r.Context().Done():
				return
			}
		}
		qwenCalls.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-qwen-" + payload.Input))
		if payload.Input == "s1" {
			s1Once.Do(func() { close(s1Done) })
		}
	}))
	defer qwenServer.Close()

	// Save Qwen (openai) first, then switch global active provider to Fish (which returns 402).
	qwenCfg := saveSpeech(t, s, speechConfig{
		Provider: "openai",
		BaseURL:  qwenServer.URL + "/v1",
		Model:    "qwen3-tts-0.6b",
		Voice:    "Vivian",
	}, nil)
	fishKey := "fish-key"
	fishCfg := saveSpeech(t, s, speechConfig{
		Provider: "fish",
		BaseURL:  fishServer.URL,
		Model:    "s3-pro",
		Voice:    "voice-fish",
		Revision: qwenCfg.Revision,
	}, &fishKey)

	// Start prefetch on d explicitly using Qwen ("openai") while global active is Fish.
	startBody, _ := json.Marshal(map[string]any{
		"revision": fishCfg.Revision,
		"provider": "openai",
		"scope":    "translation",
		"texts":    []string{"s1", "s2"},
	})
	if w := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/prefetch", bytes.NewReader(startBody)); w.Code != 200 {
		t.Fatalf("start qwen prefetch: %d %s", w.Code, w.Body.String())
	}
	select {
	case <-s1Done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for s1")
	}
	select {
	case <-s2Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for s2 to enter")
	}
	// Wait until s1 is written to disk.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if s.hasSpeechCache(d.ID, speechCacheKey(qwenCfg, "s1")) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 1. Mid-download: playing already-cached s1 must hit Qwen disk cache (0 Fish calls, 0 new Qwen calls).
	qwenBefore := qwenCalls.Load()
	w1 := speechCacheCall(t, s, fishCfg, d.ID, "s1")
	if w1.Code != 200 || w1.Header().Get("X-NeoRead-Speech-Cache") != "hit" || w1.Body.String() != "ID3-qwen-s1" || qwenCalls.Load() != qwenBefore || fishCalls.Load() != 0 {
		t.Fatalf("mid-download cached playback failed: code=%d hit=%s body=%q qwenDelta=%d fishCalls=%d",
			w1.Code, w1.Header().Get("X-NeoRead-Speech-Cache"), w1.Body.String(), qwenCalls.Load()-qwenBefore, fishCalls.Load())
	}

	// 2. Mid-download: playing uncached s3 must synthesize via running Qwen source (0 Fish calls).
	w3 := speechCacheCall(t, s, fishCfg, d.ID, "s3")
	if w3.Code != 200 || w3.Header().Get("X-NeoRead-Speech-Cache") != "miss" || w3.Body.String() != "ID3-qwen-s3" || fishCalls.Load() != 0 {
		t.Fatalf("mid-download uncached playback did not use running Qwen source: code=%d body=%q fishCalls=%d", w3.Code, w3.Body.String(), fishCalls.Load())
	}

	// Cancel running prefetch so only partial cache exists (no completed manifest entries).
	if w := request(t, s, http.MethodDelete, "/api/documents/"+d.ID+"/speech/prefetch", nil); w.Code != 200 {
		t.Fatalf("cancel prefetch: %d %s", w.Code, w.Body.String())
	}

	// Simulate app restart by clearing in-memory jobs.
	s.speechCache.mu.Lock()
	delete(s.speechCache.jobs, d.ID)
	s.speechCache.mu.Unlock()

	// 3. Idle status after partial download must report Qwen (not global Fish).
	stRes := request(t, s, http.MethodGet, "/api/documents/"+d.ID+"/speech/prefetch", nil)
	var st speechPrefetchStatus
	if stRes.Code != 200 || json.Unmarshal(stRes.Body.Bytes(), &st) != nil || st.State != "idle" || st.Provider != "openai" || st.Model != "qwen3-tts-0.6b" || st.Voice != "Vivian" || st.CacheFiles < 2 {
		t.Fatalf("idle partial status did not surface document source: %d %+v", stRes.Code, st)
	}

	// 4. Playing cached s1 and uncached s4 after partial download must still use Qwen (0 Fish calls).
	qwenBefore = qwenCalls.Load()
	w1After := speechCacheCall(t, s, fishCfg, d.ID, "s1")
	if w1After.Code != 200 || w1After.Header().Get("X-NeoRead-Speech-Cache") != "hit" || w1After.Body.String() != "ID3-qwen-s1" || qwenCalls.Load() != qwenBefore || fishCalls.Load() != 0 {
		t.Fatalf("post-partial cached playback failed: code=%d hit=%s body=%q fishCalls=%d", w1After.Code, w1After.Header().Get("X-NeoRead-Speech-Cache"), w1After.Body.String(), fishCalls.Load())
	}
	w4 := speechCacheCall(t, s, fishCfg, d.ID, "s4")
	if w4.Code != 200 || w4.Body.String() != "ID3-qwen-s4" || fishCalls.Load() != 0 {
		t.Fatalf("post-partial uncached playback did not follow document source: code=%d body=%q fishCalls=%d", w4.Code, w4.Body.String(), fishCalls.Load())
	}

	// 5. Complete full Qwen prefetch, clear jobs, and verify idle status & offline playback.
	holdS2.Store(false)
	release()
	if w := request(t, s, http.MethodPost, "/api/documents/"+d.ID+"/speech/prefetch", bytes.NewReader(startBody)); w.Code != 200 {
		t.Fatalf("complete qwen prefetch: %d %s", w.Code, w.Body.String())
	}
	waitSpeechPrefetch(t, s, d.ID, "completed")
	s.speechCache.mu.Lock()
	delete(s.speechCache.jobs, d.ID)
	s.speechCache.mu.Unlock()

	stDoneRes := request(t, s, http.MethodGet, "/api/documents/"+d.ID+"/speech/prefetch", nil)
	var stDone speechPrefetchStatus
	if stDoneRes.Code != 200 || json.Unmarshal(stDoneRes.Body.Bytes(), &stDone) != nil || stDone.State != "idle" || stDone.Provider != "openai" || stDone.Scope != "translation" {
		t.Fatalf("idle completed status did not surface Qwen source: %d %+v", stDoneRes.Code, stDone)
	}
	qwenBefore = qwenCalls.Load()
	w2 := speechCacheCall(t, s, fishCfg, d.ID, "s2")
	if w2.Code != 200 || w2.Header().Get("X-NeoRead-Speech-Cache") != "hit" || w2.Body.String() != "ID3-qwen-s2" || qwenCalls.Load() != qwenBefore || fishCalls.Load() != 0 {
		t.Fatalf("completed playback failed: code=%d hit=%s body=%q fishCalls=%d", w2.Code, w2.Header().Get("X-NeoRead-Speech-Cache"), w2.Body.String(), fishCalls.Load())
	}
}
