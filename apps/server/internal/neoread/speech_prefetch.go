package neoread

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxSpeechPrefetchBody  = 4 << 20
	maxSpeechPrefetchTexts = 10000
)

// speechPrefetchBeforeInitialSnapshot is a test hook invoked after publishing a
// prefetch job and scanning disk stats, before taking the initial HTTP snapshot.
// Always nil in production.
var speechPrefetchBeforeInitialSnapshot func(docID string)

type speechTextList []string

func (texts *speechTextList) UnmarshalJSON(data []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return errors.New("texts must be an array of strings")
	}
	parsed := make(speechTextList, len(raw))
	for i, item := range raw {
		var value *string
		if err := json.Unmarshal(item, &value); err != nil || value == nil {
			return errors.New("texts must contain only strings")
		}
		parsed[i] = *value
	}
	*texts = parsed
	return nil
}

type speechPrefetchStatus struct {
	DocumentID    string `json:"documentId"`
	State         string `json:"state"`
	Scope         string `json:"scope,omitempty"`
	Total         int    `json:"total"`
	Completed     int    `json:"completed"`
	Cached        int    `json:"cached"`
	Synthesized   int    `json:"synthesized"`
	Failed        int    `json:"failed"`
	TotalChars    int    `json:"totalChars"`
	Provider      string `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
	Voice         string `json:"voice,omitempty"`
	Error         string `json:"error,omitempty"`
	CacheFiles    int    `json:"cacheFiles"`
	CacheBytes    int64  `json:"cacheBytes"`
	DiskBytes     int64  `json:"diskBytes"`
	ResidualFiles int    `json:"residualFiles,omitempty"`
}

type speechPrefetchJob struct {
	taskID           string
	requestID        string
	documentID       string
	configKey        string
	credential       [sha256.Size]byte
	scope            string
	completeDocument bool
	startGen         uint64
	keys             []string
	reusedModels     []string
	provider         string
	model            string
	voice            string
	state            string
	total            int
	completed        int
	cached           int
	synthesized      int
	failed           int
	totalChars       int
	errMessage       string
	cancelKind       string // "user", "config", "clear", "error", or ""
	cancel           context.CancelFunc
	done             chan struct{}
}

func (j *speechPrefetchJob) snapshot(stats speechCacheDiskStats) speechPrefetchStatus {
	return speechPrefetchStatus{
		DocumentID:    j.documentID,
		State:         j.state,
		Scope:         j.scope,
		Total:         j.total,
		Completed:     j.completed,
		Cached:        j.cached,
		Synthesized:   j.synthesized,
		Failed:        j.failed,
		TotalChars:    j.totalChars,
		Provider:      j.provider,
		Model:         j.model,
		Voice:         j.voice,
		Error:         j.errMessage,
		CacheFiles:    stats.validFiles,
		CacheBytes:    stats.validBytes,
		DiskBytes:     stats.diskBytes,
		ResidualFiles: stats.residualFiles,
	}
}

func decodeWithLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, 400, "无效的请求内容")
		return false
	}
	var extra json.RawMessage
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		fail(w, 400, "无效的请求内容")
		return false
	}
	return true
}

func validSpeechPrefetchScope(scope string) bool {
	return scope == "translation" || scope == "source" || scope == "both"
}

func normalizeSpeechTexts(raw []string, allowEmpty bool) ([]string, int, bool) {
	if len(raw) > maxSpeechPrefetchTexts {
		return nil, 0, false
	}
	seen := make(map[string]bool, len(raw))
	texts := make([]string, 0, len(raw))
	totalChars := 0
	for _, item := range raw {
		if utf8.RuneCountInString(item) > 1000 {
			return nil, 0, false
		}
		text := strings.TrimSpace(item)
		if text == "" {
			return nil, 0, false
		}
		chars := utf8.RuneCountInString(text)
		if chars > 1000 {
			return nil, 0, false
		}
		if seen[text] {
			continue
		}
		seen[text] = true
		texts = append(texts, text)
		totalChars += chars
	}
	if !allowEmpty && len(texts) == 0 {
		return nil, 0, false
	}
	return texts, totalChars, true
}

func (s *Server) speechPrefetchStatusForCtx(ctx context.Context, docID string) (speechPrefetchStatus, bool) {
	stats, validKeys, ok := s.scanSpeechCacheDirCtx(ctx, docID)
	if !ok {
		return speechPrefetchStatus{}, false
	}
	conn, configErr := s.loadSpeechConfig()
	s.speechCache.mu.Lock()
	if job := s.speechCache.jobs[docID]; job != nil {
		snap := job.snapshot(stats)
		s.speechCache.mu.Unlock()
		return snap, true
	}
	s.speechCache.mu.Unlock()
	status := speechPrefetchStatus{
		DocumentID:    docID,
		State:         "idle",
		CacheFiles:    stats.validFiles,
		CacheBytes:    stats.validBytes,
		DiskBytes:     stats.diskBytes,
		ResidualFiles: stats.residualFiles,
	}
	if stats.validFiles > 0 {
		if source, ok := s.preferredDocumentSpeechSource(docID, conn, configErr == nil, validKeys); ok {
			status.Provider = source.Provider
			status.Model = source.Model
			status.Voice = source.Voice
			status.Scope = source.Scope
			return status, true
		}
	}
	if configErr == nil {
		status.Provider, status.Model, status.Voice = conn.Provider, conn.Model, conn.Voice
	}
	return status, true
}

func (s *Server) speechPrefetchStatusFor(docID string) speechPrefetchStatus {
	status, _ := s.speechPrefetchStatusForCtx(context.Background(), docID)
	return status
}

func (s *Server) getSpeechPrefetch(w http.ResponseWriter, r *http.Request) {
	docID := r.PathValue("id")
	ctx, finish, status, msg, code := s.beginSpeechDocumentTask(r.Context(), docID)
	if status != 0 {
		failWithCode(w, status, msg, code)
		return
	}
	defer finish()
	out, ok := s.speechPrefetchStatusForCtx(ctx, docID)
	if !ok {
		if r.Context().Err() == nil {
			failWithCode(w, 409, "文档不可用", "document_unavailable")
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 200, out)
}

// An omitted provider follows the global selection only at request time.
type speechProviderChoice string

func (choice *speechProviderChoice) UnmarshalJSON(raw []byte) error {
	var name string
	if json.Unmarshal(raw, &name) != nil || name == "" || name != strings.TrimSpace(name) {
		return errors.New("invalid speech provider")
	}
	*choice = speechProviderChoice(name)
	return nil
}

func (s *Server) speechForDocument(w http.ResponseWriter, revision string, choice speechProviderChoice) (speechConnection, bool) {
	saved, err := s.loadSpeechConfig()
	if err != nil {
		fail(w, 500, "无法读取朗读设置")
		return speechConnection{}, false
	}
	if saved.Revision == "" || saved.Revision != revision {
		failWithCode(w, 409, "请重新打开并确认朗读设置", "speech_config_conflict")
		return speechConnection{}, false
	}
	profile, ok := saved.profileByProvider(string(choice))
	if !ok {
		fail(w, 400, "所选朗读服务尚未配置")
		return speechConnection{}, false
	}
	return speechConnection{speechProfile: profile}, true
}

// Re-selecting a profile gives it a new global revision. Only a change to
// synthesis settings or its own credentials invalidates an already running job.
func (j *speechPrefetchJob) matches(saved speechConnection) bool {
	profile, ok := saved.profileByProvider(j.provider)
	return ok && speechConfigKey(profile.speechConfig) == j.configKey && sha256.Sum256([]byte(profile.Key)) == j.credential
}

func (s *Server) checkSpeechCache(w http.ResponseWriter, r *http.Request) {
	docID := r.PathValue("id")
	ctx, finish, status, msg, code := s.beginSpeechDocumentTask(r.Context(), docID)
	if status != 0 {
		failWithCode(w, status, msg, code)
		return
	}
	defer finish()
	var input struct {
		Revision string               `json:"revision"`
		Provider speechProviderChoice `json:"provider"`
		Texts    speechTextList       `json:"texts"`
	}
	if !decodeWithLimit(w, r, &input, maxSpeechPrefetchBody) {
		return
	}
	if input.Texts == nil {
		fail(w, 400, "待检查的朗读文本无效或超出上限")
		return
	}
	texts, _, ok := normalizeSpeechTexts([]string(input.Texts), true)
	if !ok {
		fail(w, 400, "待检查的朗读文本无效或超出上限")
		return
	}
	conn, ok := s.speechForDocument(w, input.Revision, input.Provider)
	if !ok {
		return
	}
	candidateModels := s.speechDocCandidateModels(docID, conn.speechConfig)
	presentKeys, hasDir := s.speechAudioKeySet(docID)
	cached := 0
	missingChars := 0
	corruptSeen := make(map[string]int64)
	for _, text := range texts {
		if ctx.Err() != nil {
			if r.Context().Err() == nil {
				failWithCode(w, 409, "文档不可用", "document_unavailable")
			}
			return
		}
		hit := false
		if hasDir {
			for _, model := range candidateModels {
				cand := conn.speechConfig
				cand.Model = model
				key := speechCacheKey(cand, text)
				if _, exists := presentKeys[key]; !exists {
					continue
				}
				state, size := s.inspectSpeechCacheEntry(ctx, docID, key)
				if ctx.Err() != nil {
					if r.Context().Err() == nil {
						failWithCode(w, 409, "文档不可用", "document_unavailable")
					}
					return
				}
				if state == speechCacheHit {
					hit = true
					break
				}
				if state == speechCacheCorruptSameSize {
					corruptSeen[key] = size
				}
			}
		}
		if hit {
			cached++
		} else {
			missingChars += utf8.RuneCountInString(text)
		}
	}
	corruptSameSize := len(corruptSeen)
	var corruptSameSizeBytes int64
	for _, size := range corruptSeen {
		corruptSameSizeBytes += size
	}
	stats, ok := s.speechCacheStatsCtx(ctx, docID)
	if !ok {
		if r.Context().Err() == nil {
			failWithCode(w, 409, "文档不可用", "document_unavailable")
		}
		return
	}
	if corruptSameSize > 0 {
		stats.validFiles = max(0, stats.validFiles-corruptSameSize)
		stats.validBytes = max(int64(0), stats.validBytes-corruptSameSizeBytes)
		stats.residualFiles += corruptSameSize
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 200, struct {
		Total         int   `json:"total"`
		Cached        int   `json:"cached"`
		Missing       int   `json:"missing"`
		MissingChars  int   `json:"missingChars"`
		CacheFiles    int   `json:"cacheFiles"`
		CacheBytes    int64 `json:"cacheBytes"`
		DiskBytes     int64 `json:"diskBytes"`
		ResidualFiles int   `json:"residualFiles,omitempty"`
	}{
		Total:         len(texts),
		Cached:        cached,
		Missing:       len(texts) - cached,
		MissingChars:  missingChars,
		CacheFiles:    stats.validFiles,
		CacheBytes:    stats.validBytes,
		DiskBytes:     stats.diskBytes,
		ResidualFiles: stats.residualFiles,
	})
}

func (s *Server) startSpeechPrefetch(w http.ResponseWriter, r *http.Request) {
	docID := r.PathValue("id")
	var input struct {
		Revision         string               `json:"revision"`
		Provider         speechProviderChoice `json:"provider"`
		Scope            string               `json:"scope"`
		CompleteDocument json.RawMessage      `json:"completeDocument,omitempty"`
		Texts            speechTextList       `json:"texts"`
	}
	if !decodeWithLimit(w, r, &input, maxSpeechPrefetchBody) {
		return
	}
	completeDocument := true
	if len(input.CompleteDocument) > 0 {
		var parsed *bool
		if json.Unmarshal(input.CompleteDocument, &parsed) != nil || parsed == nil {
			fail(w, 400, "无效的请求内容")
			return
		}
		completeDocument = *parsed
	}
	if input.Texts == nil {
		fail(w, 400, "没有可预下载的朗读文本，或单句过长")
		return
	}
	if !validSpeechPrefetchScope(input.Scope) {
		fail(w, 400, "无效的预下载范围")
		return
	}
	texts, totalChars, ok := normalizeSpeechTexts([]string(input.Texts), false)
	if !ok {
		fail(w, 400, "没有可预下载的朗读文本，或单句过长")
		return
	}
	conn, ok := s.speechForDocument(w, input.Revision, input.Provider)
	if !ok {
		return
	}
	if !conn.ready(w) {
		return
	}
	docCtx, doneTask, status, msg, code := s.beginSpeechDocumentTask(context.Background(), docID)
	if status != 0 {
		failWithCode(w, status, msg, code)
		return
	}
	jobCtx, jobCancel := context.WithCancel(docCtx)
	keys := make([]string, len(texts))
	for i, text := range texts {
		keys[i] = speechCacheKey(conn.speechConfig, text)
	}
	job := &speechPrefetchJob{
		taskID:           id(),
		requestID:        requestID(r.Context()),
		documentID:       docID,
		configKey:        speechConfigKey(conn.speechConfig),
		credential:       sha256.Sum256([]byte(conn.Key)),
		scope:            input.Scope,
		completeDocument: completeDocument,
		keys:             keys,
		provider:         conn.Provider,
		model:            conn.Model,
		voice:            conn.Voice,
		state:            "running",
		total:            len(texts),
		totalChars:       totalChars,
		cancel:           jobCancel,
		done:             make(chan struct{}),
	}

	// Serialize publication with scoped deletion and a concurrent config save.
	docIO := s.speechDocIO(docID)
	docIO.RLock()
	s.configMu.Lock()
	current, err := s.loadSpeechConfigUnlocked()
	if err != nil || current.Revision != input.Revision || !job.matches(current) {
		s.configMu.Unlock()
		docIO.RUnlock()
		jobCancel()
		doneTask()
		failWithCode(w, 409, "请重新打开并确认朗读设置", "speech_config_conflict")
		return
	}
	s.speechCache.mu.Lock()
	s.configMu.Unlock()
	docIO.RUnlock()
	if s.speechCache.jobs == nil {
		s.speechCache.jobs = make(map[string]*speechPrefetchJob)
	}
	if s.speechCache.clearing[docID] != nil {
		s.speechCache.mu.Unlock()
		jobCancel()
		doneTask()
		failWithCode(w, 409, "语音缓存正在清理，请重试", "speech_cache_clearing")
		return
	}
	if existing := s.speechCache.jobs[docID]; existing != nil && existing.state == "running" {
		s.speechCache.mu.Unlock()
		jobCancel()
		doneTask()
		failWithCode(w, 409, "该文档正在预下载语音", "speech_prefetch_running")
		return
	}
	job.startGen = s.speechCache.cacheGen[docID]
	s.speechCache.jobs[docID] = job
	s.speechCache.mu.Unlock()

	stats, _ := s.speechCacheStatsCtx(jobCtx, docID)
	if hook := speechPrefetchBeforeInitialSnapshot; hook != nil {
		hook(docID)
	}
	s.speechCache.mu.Lock()
	snapshot := job.snapshot(stats)
	s.speechCache.mu.Unlock()

	go s.runSpeechPrefetch(jobCtx, doneTask, job, conn, texts)
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 200, snapshot)
}

func (s *Server) runSpeechPrefetch(ctx context.Context, doneTask func(), job *speechPrefetchJob, conn speechConnection, texts []string) {
	started := time.Now()
	s.diagnosticEvent(slog.LevelInfo, "speech.prefetch.start",
		"taskId", job.taskID,
		"requestId", job.requestID,
		"documentId", job.documentID,
		"provider", job.provider,
		"scope", job.scope,
		"outcome", "running",
		"total", job.total,
		"cached", 0,
		"synthesized", 0,
		"failed", 0,
		"reasonCode", "started",
		"durationMs", int64(0),
	)
	defer func() {
		job.cancel()
		doneTask()
		close(job.done)
	}()

	candidateModels := s.speechDocCandidateModels(job.documentID, conn.speechConfig)
	workers := 2
	if conn.local() {
		workers = 1
	}
	if len(texts) < workers {
		workers = len(texts)
	}
	type speechPrefetchItem struct {
		index int
		text  string
	}
	queue := make(chan speechPrefetchItem, len(texts))
	for i, text := range texts {
		queue <- speechPrefetchItem{index: i, text: text}
	}
	close(queue)

	var wg sync.WaitGroup
	var failReason string
	var failUpstreamStatus int
	recordReusedModelUnlocked := func(model string) {
		model = strings.TrimSpace(model)
		if model == "" || model == conn.Model {
			return
		}
		if !slices.Contains(job.reusedModels, model) {
			job.reusedModels = append(job.reusedModels, model)
		}
	}
	recordFatal := func(kind, reason, message string, upstreamStatus int) {
		s.speechCache.mu.Lock()
		first := job.cancelKind == ""
		if first {
			job.cancelKind = kind
			job.errMessage = message
			failReason = reason
			failUpstreamStatus = upstreamStatus
		}
		if first && kind == "error" {
			job.failed++
		}
		s.speechCache.mu.Unlock()
		job.cancel()
	}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range queue {
				if ctx.Err() != nil {
					return
				}
				if resolvedKey, resolvedModel, ok := s.findSpeechCacheKey(job.documentID, conn.speechConfig, item.text, candidateModels); ok {
					s.speechCache.mu.Lock()
					job.keys[item.index] = resolvedKey
					recordReusedModelUnlocked(resolvedModel)
					job.cached++
					job.completed++
					s.speechCache.mu.Unlock()
					continue
				}
				// Re-verify active speech config before sending an uncached sentence upstream.
				latest, err := s.loadSpeechConfig()
				if err != nil || !job.matches(latest) {
					recordFatal("config", "config_changed", "朗读设置已更改，预下载已停止", 0)
					return
				}
				if ctx.Err() != nil {
					return
				}
				res, cached, usedKey, usedModel, writeErr := s.synthesizeCachedSpeechResolved(ctx, job.documentID, conn, item.text, false, speechPriorityLow, job.scope)
				if res.canceled {
					if ctx.Err() != nil || errors.Is(writeErr, errSpeechCacheClearing) || errors.Is(writeErr, errSpeechDocumentUnavailable) {
						return
					}
					recordFatal("error", "interrupted", "朗读合成意外中断", res.upstreamStatus)
					return
				}
				if ctx.Err() != nil {
					return
				}
				if res.httpStatus != 0 {
					recordFatal("error", res.reason, res.message, res.upstreamStatus)
					return
				}
				if writeErr != nil {
					if errors.Is(writeErr, errSpeechCacheClearing) {
						return
					}
					s.diagnosticEvent(slog.LevelWarn, "speech.cache.write_failed",
						"taskId", job.taskID,
						"requestId", job.requestID,
						"documentId", job.documentID,
						"provider", job.provider,
					)
					recordFatal("error", "cache_write", "无法写入本地语音缓存", res.upstreamStatus)
					return
				}
				s.speechCache.mu.Lock()
				if usedKey != "" {
					job.keys[item.index] = usedKey
				}
				recordReusedModelUnlocked(usedModel)
				if cached {
					job.cached++
				} else {
					job.synthesized++
				}
				job.completed++
				s.speechCache.mu.Unlock()
			}
		}()
	}
	wg.Wait()

	s.speechCache.mu.Lock()
	shouldRecordManifest := job.cancelKind == "" && ctx.Err() == nil && job.completed == job.total
	s.speechCache.mu.Unlock()

	var manifestErr error
	if shouldRecordManifest {
		manifestErr = s.recordSpeechManifestEntry(ctx, job, conn.speechConfig)
	}

	s.speechCache.mu.Lock()
	outcome := "completed"
	reasonCode := "success"
	switch job.cancelKind {
	case "error":
		job.state = "failed"
		outcome = "failed"
		reasonCode = failReason
		if reasonCode == "" {
			reasonCode = "error"
		}
	case "config":
		job.state = "failed"
		outcome = "failed"
		reasonCode = "config_changed"
		if job.errMessage == "" {
			job.errMessage = "朗读设置已更改，预下载已停止"
		}
	case "user", "clear":
		job.state = "canceled"
		outcome = "canceled"
		reasonCode = job.cancelKind
	default:
		if job.state == "completed" {
			// Published under the same lock as the manifest rename.
		} else if ctx.Err() != nil {
			job.state = "canceled"
			outcome = "canceled"
			reasonCode = "document_closed"
		} else if errors.Is(manifestErr, errSpeechCacheClearing) {
			job.state = "canceled"
			outcome = "canceled"
			reasonCode = "clear"
		} else if manifestErr != nil {
			job.state = "failed"
			outcome = "failed"
			reasonCode = "cache_write"
			if job.errMessage == "" {
				job.errMessage = "无法写入本地语音缓存清单"
			}
		} else {
			job.state = "failed"
			outcome = "failed"
			reasonCode = "incomplete"
			job.failed = job.total - job.completed
			if job.errMessage == "" {
				job.errMessage = "预下载未完整完成，请重试"
			}
		}
	}
	cachedCount := job.cached
	synthCount := job.synthesized
	failedCount := job.failed
	upstreamStatus := failUpstreamStatus
	s.speechCache.mu.Unlock()

	level := slog.LevelInfo
	if outcome == "failed" {
		level = slog.LevelError
	}
	s.diagnosticEvent(level, "speech.prefetch.finish",
		"taskId", job.taskID,
		"requestId", job.requestID,
		"documentId", job.documentID,
		"provider", job.provider,
		"scope", job.scope,
		"outcome", outcome,
		"total", job.total,
		"cached", cachedCount,
		"synthesized", synthCount,
		"failed", failedCount,
		"upstreamStatus", upstreamStatus,
		"reasonCode", reasonCode,
		"durationMs", time.Since(started).Milliseconds(),
	)
}

func (s *Server) cancelSpeechPrefetchJob(ctx context.Context, docID, kind, message string) bool {
	s.speechCache.mu.Lock()
	job := s.speechCache.jobs[docID]
	if job == nil || job.state != "running" {
		s.speechCache.mu.Unlock()
		return true
	}
	if job.cancelKind == "" {
		job.cancelKind = kind
		if message != "" {
			job.errMessage = message
		}
	}
	cancel := job.cancel
	done := job.done
	s.speechCache.mu.Unlock()

	cancel()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Server) cancelSpeechPrefetchesOnConfigChange(saved speechConnection) {
	s.speechCache.mu.Lock()
	var toCancel []context.CancelFunc
	for _, job := range s.speechCache.jobs {
		if job != nil && job.state == "running" && job.cancelKind == "" && !job.matches(saved) {
			job.cancelKind = "config"
			job.errMessage = "朗读设置已更改，预下载已停止"
			toCancel = append(toCancel, job.cancel)
		}
	}
	s.speechCache.mu.Unlock()
	for _, cancel := range toCancel {
		cancel()
	}
}

func (s *Server) cancelSpeechPrefetch(w http.ResponseWriter, r *http.Request) {
	docID := r.PathValue("id")
	ctx, finish, status, msg, code := s.beginSpeechDocumentTask(r.Context(), docID)
	if status != 0 {
		failWithCode(w, status, msg, code)
		return
	}
	defer finish()
	if !s.cancelSpeechPrefetchJob(ctx, docID, "user", "") {
		if r.Context().Err() == nil {
			fail(w, 408, "等待预下载停止超时，请重试")
		}
		return
	}
	out, ok := s.speechPrefetchStatusForCtx(ctx, docID)
	if !ok {
		if r.Context().Err() == nil {
			failWithCode(w, 409, "文档不可用", "document_unavailable")
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 200, out)
}

func (s *Server) clearSpeechCache(w http.ResponseWriter, r *http.Request) {
	docID := r.PathValue("id")
	_, doneTask, status, msg, code := s.beginSpeechDocumentTask(r.Context(), docID)
	if status != 0 {
		failWithCode(w, status, msg, code)
		return
	}
	defer doneTask()
	removedFiles, removedBytes, err := s.clearSpeechCacheForDocument(r.Context(), docID)
	if err != nil {
		fail(w, 500, "无法清理本地语音缓存")
		return
	}
	s.diagnosticEvent(slog.LevelInfo, "speech.cache.cleared",
		"requestId", requestID(r.Context()),
		"documentId", docID,
		"removedFiles", removedFiles,
		"removedBytes", removedBytes,
	)
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 200, struct {
		RemovedFiles int   `json:"removedFiles"`
		RemovedBytes int64 `json:"removedBytes"`
	}{removedFiles, removedBytes})
}

func (s *Server) getSpeechCacheSummary(w http.ResponseWriter, r *http.Request) {
	summary, err := s.speechCacheLibrarySummary(r.Context())
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, 500, "无法读取本地语音缓存汇总")
		}
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 200, summary)
}

func (s *Server) deleteSpeechCacheBatch(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Targets []struct {
			DocumentID string          `json:"documentId"`
			ConfigKey  json.RawMessage `json:"configKey"`
			Scope      json.RawMessage `json:"scope"`
		} `json:"targets"`
		PlayingDocumentIDs json.RawMessage `json:"playingDocumentIds"`
	}
	if !decodeWithLimit(w, r, &input, 1<<20) {
		return
	}
	var ids []string
	if len(input.Targets) < 1 || len(input.Targets) > 1000 || (input.PlayingDocumentIDs != nil && (json.Unmarshal(input.PlayingDocumentIDs, &ids) != nil || ids == nil || len(ids) > 100)) {
		fail(w, 400, "无效的清理目标")
		return
	}
	targets := make([]speechCacheDeleteTarget, 0, len(input.Targets))
	for _, raw := range input.Targets {
		target := speechCacheDeleteTarget{DocumentID: raw.DocumentID}
		if !safeSpeechDocumentID(target.DocumentID) {
			fail(w, 400, "无效的文档编号")
			return
		}
		// A present selector must never fall back to whole-document deletion.
		if raw.ConfigKey != nil || raw.Scope != nil {
			if json.Unmarshal(raw.ConfigKey, &target.ConfigKey) != nil || !validSpeechDigest(target.ConfigKey) || json.Unmarshal(raw.Scope, &target.Scope) != nil || !validSpeechPrefetchScope(target.Scope) {
				fail(w, 400, "无效的配置键或预下载范围")
				return
			}
		}
		targets = append(targets, target)
	}
	playing := make(map[string]bool, len(ids))
	for _, docID := range ids {
		if !safeSpeechDocumentID(docID) {
			fail(w, 400, "无效的文档编号")
			return
		}
		playing[docID] = true
	}
	result := s.deleteSpeechCacheTargets(r.Context(), targets, playing)
	if r.Context().Err() != nil {
		return
	}
	s.diagnosticEvent(slog.LevelInfo, "speech.cache.batch_deleted",
		"deletedCount", result.DeletedCount,
		"removedFiles", result.RemovedFiles,
		"removedBytes", result.RemovedBytes,
		"failedCount", len(result.Failed),
	)
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 200, result)
}

func (s *Server) clearSpeechCacheForDocument(ctx context.Context, docID string) (int, int64, error) {
	for {
		s.speechCache.mu.Lock()
		if wait := s.speechCache.clearing[docID]; wait != nil {
			s.speechCache.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				<-wait
				continue
			}
		}
		if s.speechCache.clearing == nil {
			s.speechCache.clearing = make(map[string]chan struct{})
		}
		gate := make(chan struct{})
		s.speechCache.clearing[docID] = gate
		job := s.speechCache.jobs[docID]
		var jobDone <-chan struct{}
		jobRunning := false
		if job != nil {
			jobDone = job.done
			if job.state == "running" {
				jobRunning = true
				if job.cancelKind == "" {
					job.cancelKind = "clear"
				}
			}
		}
		var flights []*speechFlight
		var flightDone []<-chan struct{}
		for flight := range s.speechCache.active[docID] {
			flights = append(flights, flight)
			flightDone = append(flightDone, flight.done)
		}
		s.speechCache.mu.Unlock()

		if jobDone != nil && jobRunning {
			job.cancel()
		}
		for _, flight := range flights {
			flight.cancel()
		}
		waitForDone := func(done <-chan struct{}) {
			select {
			case <-done:
			case <-ctx.Done():
				<-done
			}
		}
		if jobDone != nil {
			waitForDone(jobDone)
		}
		for _, done := range flightDone {
			waitForDone(done)
		}

		docIO := s.speechDocIO(docID)
		docIO.Lock()
		s.speechCache.mu.Lock()
		if s.speechCache.cacheGen == nil {
			s.speechCache.cacheGen = make(map[string]uint64)
		}
		s.speechCache.cacheGen[docID]++
		delete(s.speechCache.lastTouched, docID)
		delete(s.speechCache.recordedModels, docID)
		delete(s.speechCache.recordedSource, docID)
		if s.speechCache.jobs[docID] == job {
			delete(s.speechCache.jobs, docID)
		}
		s.speechCache.mu.Unlock()

		stats, _ := s.speechCacheStatsCtx(context.Background(), docID)
		removedFiles, removedBytes := stats.validFiles+stats.residualFiles, stats.diskBytes
		dir, err := s.speechCacheDirectory(docID, false)
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		} else if err == nil {
			err = os.RemoveAll(dir)
		}
		docIO.Unlock()

		s.speechCache.mu.Lock()
		delete(s.speechCache.clearing, docID)
		close(gate)
		s.speechCache.mu.Unlock()
		return removedFiles, removedBytes, err
	}
}
