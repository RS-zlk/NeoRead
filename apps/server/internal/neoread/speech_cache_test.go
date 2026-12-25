package neoread

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

	for label, change := range map[string]func(*speechConfig){
		"voice": func(c *speechConfig) { c.Voice = "voice-b" },
		"model": func(c *speechConfig) { c.Model = "model-b" },
	} {
		change(&cfg)
		cfg = saveSpeech(t, s, cfg, nil)
		got := speechCacheCall(t, s, cfg, d.ID, "same text")
		if got.Code != 200 || got.Header().Get("X-NeoRead-Speech-Cache") != "miss" {
			t.Fatalf("%s change did not miss: %d %s", label, got.Code, got.Header().Get("X-NeoRead-Speech-Cache"))
		}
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
	if calls.Load() != 4 {
		t.Fatalf("expected one synthesis per changed audio profile, got %d", calls.Load())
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
	releaseFirstTwo := make(chan struct{})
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
	cfg := speechCacheConfig(t, s, upstream.URL+"/v1", "qwen3-tts-0.6b", "Vivian", nil)

	// Start a 3-sentence prefetch occupying both slots; sentence 3 waits at low priority.
	if w := speechCacheStartPrefetch(t, s, d, cfg, "translation", []string{"pf-1", "pf-2", "pf-3"}); w.Code != 200 {
		t.Fatalf("start prefetch: %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for entered.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if entered.Load() != 2 {
		t.Fatalf("expected 2 concurrent prefetch workers, got %d", entered.Load())
	}

	// Queue a canceled high-priority waiter to verify cancellation does not leak slots.
	cancelCtx, cancelWait := context.WithCancel(t.Context())
	canceledDone := speechRequestAsync(s, cancelCtx, speechCacheInput(t, cfg, d.ID, "canceled-live"))
	time.Sleep(25 * time.Millisecond)
	cancelWait()
	<-canceledDone

	// Queue a real high-priority live playback request while both slots are busy.
	liveDone := speechRequestAsync(s, t.Context(), speechCacheInput(t, cfg, d.ID, "live-urgent"))
	time.Sleep(35 * time.Millisecond)

	// Release the first two prefetch requests -> live-urgent must run BEFORE pf-3.
	close(releaseFirstTwo)
	liveRec := <-liveDone
	if liveRec.Code != 200 || liveRec.Body.String() != "ID3-prio-live-urgent" {
		t.Fatalf("live playback failed: %d %s", liveRec.Code, liveRec.Body.String())
	}
	status := waitSpeechPrefetch(t, s, d.ID, "completed")
	if status.Completed != 3 {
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
	if fallbackRes.Code != 200 || json.Unmarshal(fallbackRes.Body.Bytes(), &emptyCatalog) != nil || len(emptyCatalog.Voices) != 0 {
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
