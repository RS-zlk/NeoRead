package neoread

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const speechManifestFile = "manifest.json"

type speechPriority int

const (
	speechPriorityLow speechPriority = iota
	speechPriorityHigh
)

type speechPoolWaiter struct {
	ch       chan struct{}
	granted  bool
	priority speechPriority
}

type speechServicePool struct {
	mu    sync.Mutex
	limit int
	inUse int
	high  []*speechPoolWaiter
	low   []*speechPoolWaiter
}

func (p *speechServicePool) acquire(ctx context.Context, priority speechPriority) bool {
	return p.acquireWaiter(ctx, &speechPoolWaiter{priority: priority})
}

// The same ticket is used even if playback joins before the flight goroutine starts.
func (p *speechServicePool) promote(waiter *speechPoolWaiter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if waiter.priority == speechPriorityHigh || waiter.granted {
		return
	}
	waiter.priority = speechPriorityHigh
	if waiter.ch != nil {
		p.low = removeSpeechWaiter(p.low, waiter)
		p.high = append(p.high, waiter)
	}
}

func (p *speechServicePool) acquireWaiter(ctx context.Context, waiter *speechPoolWaiter) bool {
	p.mu.Lock()
	if ctx != nil && ctx.Err() != nil {
		p.mu.Unlock()
		return false
	}
	priority := waiter.priority
	if p.inUse < p.limit && len(p.high) == 0 && (priority == speechPriorityHigh || len(p.low) == 0) {
		p.inUse++
		waiter.granted = true
		p.mu.Unlock()
		return true
	}
	waiter.ch = make(chan struct{})
	if priority == speechPriorityHigh {
		p.high = append(p.high, waiter)
	} else {
		p.low = append(p.low, waiter)
	}
	p.mu.Unlock()

	if ctx == nil {
		<-waiter.ch
		return true
	}
	select {
	case <-waiter.ch:
		if ctx.Err() != nil {
			p.release()
			return false
		}
		return true
	case <-ctx.Done():
		p.mu.Lock()
		if waiter.granted {
			// A slot was just transferred to us; pass it forward without leaking.
			p.releaseUnlocked()
			p.mu.Unlock()
			return false
		}
		if waiter.priority == speechPriorityHigh {
			p.high = removeSpeechWaiter(p.high, waiter)
		} else {
			p.low = removeSpeechWaiter(p.low, waiter)
		}
		waiter.ch = nil // A late promotion must not requeue this canceled ticket.
		p.mu.Unlock()
		return false
	}
}

func (p *speechServicePool) release() {
	p.mu.Lock()
	p.releaseUnlocked()
	p.mu.Unlock()
}

func (p *speechServicePool) releaseUnlocked() {
	if len(p.high) > 0 {
		next := p.high[0]
		p.high = p.high[1:]
		next.granted = true
		close(next.ch)
		return
	}
	if len(p.low) > 0 {
		next := p.low[0]
		p.low = p.low[1:]
		next.granted = true
		close(next.ch)
		return
	}
	if p.inUse > 0 {
		p.inUse--
	}
}

func removeSpeechWaiter(list []*speechPoolWaiter, target *speechPoolWaiter) []*speechPoolWaiter {
	for i, item := range list {
		if item == target {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

type speechCacheSourceRef struct {
	Provider  string `json:"provider"`
	BaseURL   string `json:"baseUrl,omitempty"`
	Model     string `json:"model,omitempty"`
	Voice     string `json:"voice,omitempty"`
	Scope     string `json:"scope,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

func (ref speechCacheSourceRef) config() speechConfig {
	return speechConfig{
		Provider: ref.Provider,
		BaseURL:  ref.BaseURL,
		Model:    ref.Model,
		Voice:    ref.Voice,
	}
}

type speechCacheManifest struct {
	PreferredConfigKey string                              `json:"preferredConfigKey,omitempty"`
	Version            int                                 `json:"version"`
	LastPlayedAt       string                              `json:"lastPlayedAt,omitempty"`
	Models             []string                            `json:"models,omitempty"`
	LastSource         *speechCacheSourceRef               `json:"lastSource,omitempty"`
	Entries            map[string]speechCacheManifestEntry `json:"entries"`
}

type speechCacheManifestEntry struct {
	ConfigKey     string   `json:"configKey"`
	Provider      string   `json:"provider"`
	BaseURL       string   `json:"baseUrl,omitempty"`
	Model         string   `json:"model,omitempty"`
	Voice         string   `json:"voice,omitempty"`
	Scope         string   `json:"scope"`
	Complete      bool     `json:"complete"`
	TextDigest    string   `json:"textDigest"`
	Keys          []string `json:"keys"`
	SentenceCount int      `json:"sentenceCount"`
	CompletedAt   string   `json:"completedAt"`
}

type speechCacheEntrySummary struct {
	ConfigKey           string `json:"configKey"`
	Provider            string `json:"provider"`
	BaseURL             string `json:"baseUrl,omitempty"`
	Model               string `json:"model,omitempty"`
	Voice               string `json:"voice,omitempty"`
	Scope               string `json:"scope"`
	Complete            bool   `json:"complete"`
	Verified            bool   `json:"verified"`
	MatchesActiveConfig bool   `json:"matchesActiveConfig"`
	SentenceCount       int    `json:"sentenceCount"`
	PresentFiles        int    `json:"presentFiles"`
	Bytes               int64  `json:"bytes"`
	CompletedAt         string `json:"completedAt"`
}

type speechCacheDocumentSummary struct {
	DocumentID           string                    `json:"documentId"`
	Title                string                    `json:"title"`
	Library              string                    `json:"library"`
	Type                 string                    `json:"type"`
	Trashed              bool                      `json:"trashed,omitempty"`
	ReadyAnyConfig       bool                      `json:"readyAnyConfig"`
	ReadyProvider        string                    `json:"readyProvider,omitempty"`
	ReadyModel           string                    `json:"readyModel,omitempty"`
	ReadyVoice           string                    `json:"readyVoice,omitempty"`
	ReadyForActiveConfig bool                      `json:"readyForActiveConfig"`
	ReadyScopes          []string                  `json:"readyScopes,omitempty"`
	ReadyCompletedAt     string                    `json:"readyCompletedAt,omitempty"`
	Unverified           bool                      `json:"unverified"`
	Running              bool                      `json:"running"`
	CacheFiles           int                       `json:"cacheFiles"`
	CacheBytes           int64                     `json:"cacheBytes"`
	DiskBytes            int64                     `json:"diskBytes"`
	ResidualFiles        int                       `json:"residualFiles,omitempty"`
	LastOpenedAt         string                    `json:"lastOpenedAt,omitempty"`
	LastPlayedAt         string                    `json:"lastPlayedAt,omitempty"`
	LastActivityAt       string                    `json:"lastActivityAt,omitempty"`
	Entries              []speechCacheEntrySummary `json:"entries"`
}

type speechCacheLibrarySummary struct {
	ActiveConfigKey string                       `json:"activeConfigKey,omitempty"`
	ActiveProvider  string                       `json:"activeProvider,omitempty"`
	ActiveModel     string                       `json:"activeModel,omitempty"`
	ActiveVoice     string                       `json:"activeVoice,omitempty"`
	TotalDocuments  int                          `json:"totalDocuments"`
	TotalFiles      int                          `json:"totalFiles"`
	TotalBytes      int64                        `json:"totalBytes"`
	Documents       []speechCacheDocumentSummary `json:"documents"`
}

type speechCacheDeleteTarget struct {
	DocumentID string `json:"documentId"`
	ConfigKey  string `json:"configKey,omitempty"`
	Scope      string `json:"scope,omitempty"`
}

type speechCacheDeleteFailure struct {
	DocumentID string `json:"documentId"`
	ConfigKey  string `json:"configKey,omitempty"`
	Scope      string `json:"scope,omitempty"`
	ReasonCode string `json:"reasonCode"`
	Message    string `json:"message"`
}

type speechCacheBatchDeleteResult struct {
	DeletedCount int                        `json:"deletedCount"`
	RemovedFiles int                        `json:"removedFiles"`
	RemovedBytes int64                      `json:"removedBytes"`
	Failed       []speechCacheDeleteFailure `json:"failed"`
}

var (
	errSpeechCacheClearing       = errors.New("speech cache is being cleared")
	errSpeechDocumentUnavailable = errors.New("speech document unavailable")
)

// speechCacheBeforeWrite is a test hook invoked inside writeSpeechCache after
// acquiring docIO.RLock() and before writing to disk. Always nil in production.
var speechCacheBeforeWrite func(docID string)

// speechCacheBeforeCheckRead is a test hook invoked before inspecting each
// cached speech entry during checkSpeechCache. Always nil in production.
var speechCacheBeforeCheckRead func(docID, key string)

type speechCacheEntryState int

const (
	speechCacheMiss speechCacheEntryState = iota
	speechCacheHit
	speechCacheCorruptSameSize
)

type speechCacheDiskStats struct {
	validFiles    int
	validBytes    int64
	residualFiles int
	diskBytes     int64
}

type speechFlight struct {
	ticket   speechPoolWaiter
	docID    string
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	waiters  int
	result   speechSynthResult
	writeErr error
}

type speechDocumentLocks struct {
	sync.RWMutex
	manifest sync.Mutex // serialize manifest read/modify/write under a shared document lock
}

type speechCacheState struct {
	mu             sync.Mutex
	flights        map[string]*speechFlight
	active         map[string]map[*speechFlight]struct{}
	cacheGen       map[string]uint64
	docLocks       map[string]*speechDocumentLocks
	jobs           map[string]*speechPrefetchJob
	clearing       map[string]chan struct{}
	pools          map[string]*speechServicePool
	lastTouched    map[string]time.Time
	recordedModels map[string]map[string]bool
	recordedSource map[string]string
}

func (s *Server) speechPoolFor(cfg speechConfig) *speechServicePool {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	key := cfg.Provider + "|" + base
	limit := 2
	if cfg.local() {
		limit = 1
	}
	s.speechCache.mu.Lock()
	defer s.speechCache.mu.Unlock()
	if s.speechCache.pools == nil {
		s.speechCache.pools = make(map[string]*speechServicePool)
	}
	pool := s.speechCache.pools[key]
	if pool == nil {
		pool = &speechServicePool{limit: limit}
		s.speechCache.pools[key] = pool
	}
	return pool
}

func (s *Server) synthesizeWithPriority(ctx context.Context, conn speechConnection, text string, priority speechPriority) speechSynthResult {
	pool := s.speechPoolFor(conn.speechConfig)
	if !pool.acquire(ctx, priority) {
		return speechSynthResult{reason: "canceled", canceled: true}
	}
	defer pool.release()
	return conn.synthesize(ctx, text)
}

func validSpeechDigest(key string) bool {
	if len(key) != sha256.Size*2 {
		return false
	}
	for _, c := range key {
		if !(c >= 'a' && c <= 'f' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func speechConfigKey(cfg speechConfig) string {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	payload, _ := json.Marshal([]string{"v1", cfg.Provider, base, cfg.Model, cfg.Voice})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func speechManifestEntryID(configKey, scope string) string {
	return configKey + ":" + scope
}

func speechKeysDigest(keys []string) string {
	payload, _ := json.Marshal(keys)
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func (s *Server) speechDocIO(docID string) *speechDocumentLocks {
	s.speechCache.mu.Lock()
	defer s.speechCache.mu.Unlock()
	if s.speechCache.docLocks == nil {
		s.speechCache.docLocks = make(map[string]*speechDocumentLocks)
	}
	lock := s.speechCache.docLocks[docID]
	if lock == nil {
		lock = &speechDocumentLocks{}
		s.speechCache.docLocks[docID] = lock
	}
	return lock
}

func speechCacheKey(cfg speechConfig, text string) string {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	payload, _ := json.Marshal([]string{"v1", cfg.Provider, base, cfg.Model, cfg.Voice, strings.TrimSpace(text)})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func speechPresetModels(provider string) []string {
	switch provider {
	case "fish":
		return []string{"s3-pro", "s3-pro-free", "drama-3", "s2.1-pro", "s2.1-pro-free", "s2-pro", "s1"}
	case "openai":
		return []string{"gpt-4o-mini-tts", "tts-1", "tts-1-hd"}
	case "elevenlabs":
		return []string{"eleven_multilingual_v2", "eleven_v3", "eleven_flash_v2_5", "eleven_turbo_v2_5"}
	case "kokoro":
		return []string{"kokoro"}
	default:
		return nil
	}
}

func mergeObservedSpeechModels(existing []string, additions ...string) []string {
	const maxObservedModels = 64
	out := make([]string, 0, min(len(existing)+len(additions), maxObservedModels))
	seen := make(map[string]bool)
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] || len(out) >= maxObservedModels {
			return
		}
		seen[m] = true
		out = append(out, m)
	}
	for _, m := range additions {
		add(m)
	}
	for _, m := range existing {
		add(m)
	}
	return out
}

// speechCandidateModels returns ordered model names to check when reusing cached
// sentences for the same (provider, baseUrl, voice): current model first, then
// paired free/paid counterpart, document-observed models, and provider presets.
func speechCandidateModels(cfg speechConfig, manifest speechCacheManifest, hasManifest bool) []string {
	models := make([]string, 0, 8)
	seen := make(map[string]bool)
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" && len(models) > 0 {
			return
		}
		if seen[m] {
			return
		}
		seen[m] = true
		models = append(models, m)
	}
	add(cfg.Model)
	if strings.TrimSpace(cfg.Model) == "" {
		return models
	}
	if trimmed, ok := strings.CutSuffix(cfg.Model, "-free"); ok && trimmed != "" {
		add(trimmed)
	} else {
		add(cfg.Model + "-free")
	}
	if hasManifest {
		base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
		var matchingEntries []speechCacheManifestEntry
		for _, entry := range manifest.Entries {
			if entry.Provider == cfg.Provider && strings.TrimRight(strings.TrimSpace(entry.BaseURL), "/") == base && entry.Voice == cfg.Voice {
				matchingEntries = append(matchingEntries, entry)
			}
		}
		sort.Slice(matchingEntries, func(i, j int) bool {
			a, _ := parseSpeechTimestamp(matchingEntries[i].CompletedAt)
			b, _ := parseSpeechTimestamp(matchingEntries[j].CompletedAt)
			if !a.Equal(b) {
				return a.After(b)
			}
			return matchingEntries[i].Model < matchingEntries[j].Model
		})
		for _, entry := range matchingEntries {
			add(entry.Model)
		}
		for _, m := range manifest.Models {
			add(m)
		}
	}
	for _, m := range speechPresetModels(cfg.Provider) {
		add(m)
	}
	return models
}

func (s *Server) speechDocCandidateModels(docID string, cfg speechConfig) []string {
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return speechCandidateModels(cfg, speechCacheManifest{}, false)
	}
	manifest, ok := readSpeechManifestFromDir(dir)
	return speechCandidateModels(cfg, manifest, ok)
}

func (s *Server) speechAudioKeySet(docID string) (map[string]struct{}, bool) {
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return nil, false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	keys := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".tmp-") || name == speechManifestFile {
			continue
		}
		ext := filepath.Ext(name)
		if _, isAudio := speechExtensionMediaType(ext); !isAudio {
			continue
		}
		keys[strings.TrimSuffix(name, ext)] = struct{}{}
	}
	return keys, true
}

func (s *Server) findSpeechCacheKey(docID string, cfg speechConfig, text string, models []string) (string, string, bool) {
	for _, model := range models {
		cand := cfg
		cand.Model = model
		key := speechCacheKey(cand, text)
		if s.hasSpeechCache(docID, key) {
			return key, model, true
		}
	}
	return "", "", false
}

func (s *Server) readSpeechCacheForConfig(docID string, cfg speechConfig, text string) (string, string, []byte, string, bool) {
	for _, model := range s.speechDocCandidateModels(docID, cfg) {
		cand := cfg
		cand.Model = model
		key := speechCacheKey(cand, text)
		if data, mediaType, ok := s.readSpeechCache(docID, key); ok {
			return key, model, data, mediaType, true
		}
	}
	return "", "", nil, "", false
}

func speechMediaExtension(mediaType string) string {
	if mediaType == "audio/wav" {
		return ".wav"
	}
	return ".mp3"
}

func speechExtensionMediaType(ext string) (string, bool) {
	switch ext {
	case ".mp3":
		return "audio/mpeg", true
	case ".wav":
		return "audio/wav", true
	default:
		return "", false
	}
}

func safeSpeechDocumentID(docID string) bool {
	if docID == "" || docID == "." || docID == ".." || filepath.Base(docID) != docID {
		return false
	}
	for _, char := range docID {
		if (char < 'a' || char > 'z') && (char < 'A' || char > 'Z') && (char < '0' || char > '9') && char != '-' && char != '_' {
			return false
		}
	}
	return true
}

// speechCacheDirectory checks each cache path component with Lstat before use.
// Cache folders are private to NeoRead and are created with mode 0700.
func (s *Server) speechCacheDirectory(docID string, create bool) (string, error) {
	if !safeSpeechDocumentID(docID) {
		return "", errors.New("invalid document id")
	}
	root := s.Store.Root
	for _, part := range []string{"cache", docID, "speech"} {
		root = filepath.Join(root, part)
		info, err := os.Lstat(root)
		if errors.Is(err, os.ErrNotExist) && create {
			if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return "", err
			}
			info, err = os.Lstat(root)
		}
		if errors.Is(err, os.ErrNotExist) {
			return "", os.ErrNotExist
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", errors.New("unsafe cache directory")
		}
		if create && part == "speech" {
			if err := os.Chmod(root, 0700); err != nil {
				return "", err
			}
		}
	}
	return root, nil
}

func (s *Server) beginSpeechDocumentTask(parent context.Context, docID string) (context.Context, func(), int, string, string) {
	if !safeSpeechDocumentID(docID) {
		return nil, nil, 400, "无效的文档编号", ""
	}
	ctx, done, err := s.beginDocumentTask(parent, docID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, 404, "文档不存在", ""
		}
		return nil, nil, 409, "文档不可用", "document_unavailable"
	}
	return ctx, done, 0, "", ""
}

func validSpeechAudioPayload(data []byte, ext string) bool {
	if len(data) == 0 || len(data) > maxSpeechAudio {
		return false
	}
	if ext == ".wav" {
		return len(data) > 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE"
	}
	return true
}

func validSpeechCacheFile(path string) (os.FileInfo, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxSpeechAudio {
		return nil, false
	}
	if filepath.Ext(path) == ".wav" && info.Size() <= 12 {
		return nil, false
	}
	return info, true
}

func readSpeechCacheMeta(audioPath string) (int64, string, bool) {
	metaPath := audioPath + ".meta"
	info, err := os.Lstat(metaPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 256 {
		return 0, "", false
	}
	file, err := os.Open(metaPath)
	if err != nil {
		return 0, "", false
	}
	statInfo, statErr := file.Stat()
	if statErr != nil || !os.SameFile(info, statInfo) {
		_ = file.Close()
		return 0, "", false
	}
	raw, readErr := io.ReadAll(io.LimitReader(file, 257))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(raw) > 256 {
		return 0, "", false
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 3 || fields[0] != "v1" || len(fields[2]) != 64 {
		return 0, "", false
	}
	wantSize, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || wantSize <= 0 || wantSize > maxSpeechAudio {
		return 0, "", false
	}
	if _, err := hex.DecodeString(fields[2]); err != nil {
		return 0, "", false
	}
	return wantSize, strings.ToLower(fields[2]), true
}

func readVerifiedSpeechCacheFileWithMeta(path string, info os.FileInfo, wantSize int64, wantHash string) ([]byte, bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	statInfo, statErr := file.Stat()
	if statErr != nil || !os.SameFile(info, statInfo) || !statInfo.Mode().IsRegular() || statInfo.Size() != wantSize {
		_ = file.Close()
		return nil, false
	}
	data, readErr := io.ReadAll(io.LimitReader(file, maxSpeechAudio+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || int64(len(data)) != wantSize {
		return nil, false
	}
	if !validSpeechAudioPayload(data, filepath.Ext(path)) {
		return nil, false
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != wantHash {
		return nil, false
	}
	return data, true
}

func readVerifiedSpeechCacheFile(path string) ([]byte, os.FileInfo, bool) {
	info, ok := validSpeechCacheFile(path)
	if !ok {
		return nil, nil, false
	}
	wantSize, wantHash, ok := readSpeechCacheMeta(path)
	if !ok || wantSize != info.Size() {
		return nil, nil, false
	}
	data, ok := readVerifiedSpeechCacheFileWithMeta(path, info, wantSize, wantHash)
	if !ok {
		return nil, nil, false
	}
	return data, info, true
}

func (s *Server) inspectSpeechCacheEntry(ctx context.Context, docID, key string) (speechCacheEntryState, int64) {
	if ctx != nil && ctx.Err() != nil {
		return speechCacheMiss, 0
	}
	if hook := speechCacheBeforeCheckRead; hook != nil {
		hook(docID, key)
	}
	if ctx != nil && ctx.Err() != nil {
		return speechCacheMiss, 0
	}
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return speechCacheMiss, 0
	}
	var corruptSize int64
	for _, ext := range []string{".mp3", ".wav"} {
		path := filepath.Join(dir, key+ext)
		info, ok := validSpeechCacheFile(path)
		if !ok {
			continue
		}
		wantSize, wantHash, ok := readSpeechCacheMeta(path)
		if !ok || wantSize != info.Size() {
			continue
		}
		if _, ok := readVerifiedSpeechCacheFileWithMeta(path, info, wantSize, wantHash); ok {
			return speechCacheHit, info.Size()
		}
		corruptSize = info.Size()
	}
	if corruptSize > 0 {
		return speechCacheCorruptSameSize, corruptSize
	}
	return speechCacheMiss, 0
}

func writePrivateAtomicFile(dir, finalPath string, data []byte, commit func(string, string) error) error {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return commit(tmpPath, finalPath)
}

func (s *Server) hasSpeechCache(docID, key string) bool {
	_, _, ok := s.readSpeechCache(docID, key)
	return ok
}

func (s *Server) readSpeechCache(docID, key string) ([]byte, string, bool) {
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return nil, "", false
	}
	for _, ext := range []string{".mp3", ".wav"} {
		path := filepath.Join(dir, key+ext)
		data, _, ok := readVerifiedSpeechCacheFile(path)
		if !ok {
			continue
		}
		mediaType, _ := speechExtensionMediaType(ext)
		return data, mediaType, true
	}
	return nil, "", false
}

func (s *Server) speechCacheGeneration(docID string) uint64 {
	s.speechCache.mu.Lock()
	defer s.speechCache.mu.Unlock()
	return s.speechCache.cacheGen[docID]
}

func (s *Server) writeSpeechCache(ctx context.Context, docID, key string, expectedGen uint64, audio []byte, mediaType string) error {
	ext := speechMediaExtension(mediaType)
	if !validSpeechAudioPayload(audio, ext) {
		return errors.New("invalid speech audio payload")
	}
	docIO := s.speechDocIO(docID)
	docIO.RLock()
	defer docIO.RUnlock()
	if hook := speechCacheBeforeWrite; hook != nil {
		hook(docID)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.speechCache.mu.Lock()
	blocked := s.speechCache.clearing[docID] != nil || s.speechCache.cacheGen[docID] != expectedGen
	s.speechCache.mu.Unlock()
	if blocked {
		return errSpeechCacheClearing
	}
	dir, err := s.speechCacheDirectory(docID, true)
	if err != nil {
		return err
	}
	finalPath := filepath.Join(dir, key+ext)
	if err := writePrivateAtomicFile(dir, finalPath, audio, os.Rename); err != nil {
		return err
	}
	sum := sha256.Sum256(audio)
	meta := []byte(fmt.Sprintf("v1 %d %s\n", len(audio), hex.EncodeToString(sum[:])))
	if err := writePrivateAtomicFile(dir, finalPath+".meta", meta, os.Rename); err != nil {
		_ = os.Remove(finalPath)
		return err
	}
	otherPath := filepath.Join(dir, key+map[bool]string{true: ".mp3", false: ".wav"}[ext == ".wav"])
	_ = os.Remove(otherPath)
	_ = os.Remove(otherPath + ".meta")
	return nil
}

func (s *Server) scanSpeechCacheDirCtx(ctx context.Context, docID string) (speechCacheDiskStats, map[string]int64, bool) {
	if ctx != nil && ctx.Err() != nil {
		return speechCacheDiskStats{}, nil, false
	}
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return speechCacheDiskStats{}, nil, true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return speechCacheDiskStats{}, nil, true
	}
	var stats speechCacheDiskStats
	validKeys := make(map[string]int64)
	for _, entry := range entries {
		if ctx != nil && ctx.Err() != nil {
			return speechCacheDiskStats{}, nil, false
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".tmp-") || name == speechManifestFile {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		ext := filepath.Ext(name)
		if _, isAudio := speechExtensionMediaType(ext); isAudio {
			stats.diskBytes += info.Size()
			if _, ok := validSpeechCacheFile(path); ok {
				if wantSize, _, ok := readSpeechCacheMeta(path); ok && wantSize == info.Size() {
					stats.validFiles++
					stats.validBytes += info.Size()
					key := strings.TrimSuffix(name, ext)
					validKeys[key] = info.Size()
					continue
				}
			}
			stats.residualFiles++
			continue
		}
		if strings.HasSuffix(name, ".meta") {
			stats.diskBytes += info.Size()
			audioPath := strings.TrimSuffix(path, ".meta")
			audioInfo, ok := validSpeechCacheFile(audioPath)
			if !ok {
				stats.residualFiles++
				continue
			}
			wantSize, _, ok := readSpeechCacheMeta(audioPath)
			if !ok || wantSize != audioInfo.Size() {
				stats.residualFiles++
			}
			continue
		}
		stats.diskBytes += info.Size()
		stats.residualFiles++
	}
	return stats, validKeys, true
}

func (s *Server) speechCacheStatsCtx(ctx context.Context, docID string) (speechCacheDiskStats, bool) {
	stats, _, ok := s.scanSpeechCacheDirCtx(ctx, docID)
	return stats, ok
}

func (s *Server) speechCacheStats(docID string) (files int, totalBytes int64) {
	stats, _ := s.speechCacheStatsCtx(context.Background(), docID)
	return stats.validFiles, stats.validBytes
}

func readSpeechManifestFromDir(dir string) (speechCacheManifest, bool) {
	path := filepath.Join(dir, speechManifestFile)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 8<<20 {
		return speechCacheManifest{}, false
	}
	file, err := os.Open(path)
	if err != nil {
		return speechCacheManifest{}, false
	}
	statInfo, statErr := file.Stat()
	if statErr != nil || !os.SameFile(info, statInfo) {
		_ = file.Close()
		return speechCacheManifest{}, false
	}
	raw, readErr := io.ReadAll(io.LimitReader(file, (8<<20)+1))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(raw) > 8<<20 {
		return speechCacheManifest{}, false
	}
	var manifest speechCacheManifest
	if json.Unmarshal(raw, &manifest) != nil || manifest.Version != 1 {
		return speechCacheManifest{}, false
	}
	if manifest.Entries == nil {
		manifest.Entries = make(map[string]speechCacheManifestEntry)
	}
	return manifest, true
}

func writeSpeechManifestToDir(dir string, manifest speechCacheManifest, commit func(string, string) error) error {
	path := filepath.Join(dir, speechManifestFile)
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() || err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("unsafe speech manifest")
	}
	manifest.Version = 1
	if manifest.Entries == nil {
		manifest.Entries = make(map[string]speechCacheManifestEntry)
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if len(raw) > 8<<20 {
		return errors.New("speech manifest too large")
	}
	return writePrivateAtomicFile(dir, path, raw, commit)
}

func (s *Server) recordSpeechManifestEntry(ctx context.Context, job *speechPrefetchJob, cfg speechConfig) error {
	docID := job.documentID
	docIO := s.speechDocIO(docID)
	docIO.RLock()
	defer docIO.RUnlock()
	docIO.manifest.Lock()
	defer docIO.manifest.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return err
	}
	manifest, ok := readSpeechManifestFromDir(dir)
	if !ok {
		manifest = speechCacheManifest{
			Version: 1,
			Entries: make(map[string]speechCacheManifestEntry),
		}
	}
	cfgKey := speechConfigKey(cfg)
	keys := job.keys
	manifest.Entries[speechManifestEntryID(cfgKey, job.scope)] = speechCacheManifestEntry{
		ConfigKey:     cfgKey,
		Provider:      cfg.Provider,
		BaseURL:       strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		Model:         cfg.Model,
		Voice:         cfg.Voice,
		Scope:         job.scope,
		Complete:      job.completeDocument,
		TextDigest:    speechKeysDigest(keys),
		Keys:          keys,
		SentenceCount: len(keys),
		CompletedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	}
	if job.completeDocument {
		manifest.PreferredConfigKey = cfgKey
	}
	observed := make([]string, 0, 1+len(job.reusedModels))
	observed = append(observed, cfg.Model)
	observed = append(observed, job.reusedModels...)
	manifest.Models = mergeObservedSpeechModels(manifest.Models, observed...)
	manifest.LastSource = &speechCacheSourceRef{
		Provider:  cfg.Provider,
		BaseURL:   strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		Model:     cfg.Model,
		Voice:     cfg.Voice,
		Scope:     job.scope,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	// Only the atomic rename and terminal transition need to exclude cancellation.
	return writeSpeechManifestToDir(dir, manifest, func(tmp, path string) error {
		s.speechCache.mu.Lock()
		defer s.speechCache.mu.Unlock()
		if s.speechCache.clearing[docID] != nil || s.speechCache.cacheGen[docID] != job.startGen {
			return errSpeechCacheClearing
		}
		if ctx.Err() != nil || job.cancelKind != "" || s.speechCache.jobs[docID] != job {
			return context.Canceled
		}
		if err := os.Rename(tmp, path); err != nil {
			return err
		}
		job.state = "completed"
		return nil
	})
}

func (s *Server) recordSpeechObservedWrite(ctx context.Context, docID string, gen uint64, cfg speechConfig, recordSource bool, scope string) {
	model := strings.TrimSpace(cfg.Model)
	sourceTag := ""
	if recordSource && cfg.Provider != "" {
		sourceTag = speechConfigKey(cfg) + ":" + scope
	}
	if model == "" && sourceTag == "" {
		return
	}
	s.speechCache.mu.Lock()
	if s.speechCache.clearing[docID] != nil || s.speechCache.cacheGen[docID] != gen {
		s.speechCache.mu.Unlock()
		return
	}
	needModel := model != "" && !s.speechCache.recordedModels[docID][model]
	needSource := sourceTag != "" && s.speechCache.recordedSource[docID] != sourceTag
	s.speechCache.mu.Unlock()
	if !needModel && !needSource {
		return
	}

	docIO := s.speechDocIO(docID)
	docIO.RLock()
	defer docIO.RUnlock()
	docIO.manifest.Lock()
	defer docIO.manifest.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return
	}
	s.speechCache.mu.Lock()
	blocked := s.speechCache.clearing[docID] != nil || s.speechCache.cacheGen[docID] != gen
	needModel = model != "" && !s.speechCache.recordedModels[docID][model]
	needSource = sourceTag != "" && s.speechCache.recordedSource[docID] != sourceTag
	s.speechCache.mu.Unlock()
	if blocked || (!needModel && !needSource) {
		return
	}
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return
	}
	manifest, ok := readSpeechManifestFromDir(dir)
	if !ok {
		manifest = speechCacheManifest{
			Version: 1,
			Entries: make(map[string]speechCacheManifestEntry),
		}
	}
	changed := false
	if needModel && !slices.Contains(manifest.Models, model) {
		manifest.Models = mergeObservedSpeechModels(manifest.Models, model)
		changed = true
	}
	if needSource {
		base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
		sameLast := manifest.LastSource != nil &&
			manifest.LastSource.Provider == cfg.Provider &&
			strings.TrimRight(strings.TrimSpace(manifest.LastSource.BaseURL), "/") == base &&
			manifest.LastSource.Model == cfg.Model &&
			manifest.LastSource.Voice == cfg.Voice &&
			(scope == "" || manifest.LastSource.Scope == scope)
		if !sameLast {
			manifest.LastSource = &speechCacheSourceRef{
				Provider:  cfg.Provider,
				BaseURL:   base,
				Model:     cfg.Model,
				Voice:     cfg.Voice,
				Scope:     scope,
				UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
			}
			changed = true
		}
	}
	if changed {
		err := writeSpeechManifestToDir(dir, manifest, func(tmp, path string) error {
			s.speechCache.mu.Lock()
			defer s.speechCache.mu.Unlock()
			if s.speechCache.clearing[docID] != nil || s.speechCache.cacheGen[docID] != gen {
				return errSpeechCacheClearing
			}
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			return os.Rename(tmp, path)
		})
		if err != nil {
			return
		}
	}
	s.speechCache.mu.Lock()
	if s.speechCache.clearing[docID] == nil && s.speechCache.cacheGen[docID] == gen {
		if model != "" {
			if s.speechCache.recordedModels == nil {
				s.speechCache.recordedModels = make(map[string]map[string]bool)
			}
			if s.speechCache.recordedModels[docID] == nil {
				s.speechCache.recordedModels[docID] = make(map[string]bool)
			}
			s.speechCache.recordedModels[docID][model] = true
		}
		if sourceTag != "" {
			if s.speechCache.recordedSource == nil {
				s.speechCache.recordedSource = make(map[string]string)
			}
			s.speechCache.recordedSource[docID] = sourceTag
		}
	}
	s.speechCache.mu.Unlock()
}

// playbackSpeechConnection selects the document's active running prefetch
// profile, or its preferred pre-downloaded provider profile when different from
// the global active provider, so playing a document mid-download or after
// pre-download automatically uses that document's own source without manual
// switching in speech settings.
func (s *Server) playbackSpeechConnection(docID string, global speechConnection) speechConnection {
	if docID == "" {
		return global
	}
	s.speechCache.mu.Lock()
	var runningProvider, runningConfigKey string
	if job := s.speechCache.jobs[docID]; job != nil && job.state == "running" && job.cancelKind == "" {
		runningProvider = job.provider
		runningConfigKey = job.configKey
	}
	s.speechCache.mu.Unlock()
	if runningProvider != "" {
		profile, ok := global.profileByProvider(runningProvider)
		if ok && profile.valid() && !profile.missingKey() && speechConfigKey(profile.speechConfig) == runningConfigKey {
			return speechConnection{speechProfile: profile}
		}
		return global
	}
	stats, validKeys, ok := s.scanSpeechCacheDirCtx(context.Background(), docID)
	if !ok || stats.validFiles == 0 {
		return global
	}
	source, found := s.preferredDocumentSpeechSource(docID, global, global.valid() && global.Revision != "", validKeys)
	if !found || source.Provider == "" || source.Provider == global.Provider {
		return global
	}
	profile, ok := global.profileByProvider(source.Provider)
	if !ok || !profile.valid() || profile.missingKey() {
		return global
	}
	if speechConfigKey(profile.speechConfig) == speechConfigKey(source.config()) {
		return speechConnection{speechProfile: profile}
	}
	// Also allow model-switch siblings for the same (provider, baseUrl, voice).
	if profile.Provider == source.Provider &&
		strings.TrimRight(strings.TrimSpace(profile.BaseURL), "/") == strings.TrimRight(strings.TrimSpace(source.BaseURL), "/") &&
		profile.Voice == source.Voice {
		return speechConnection{speechProfile: profile}
	}
	return global
}

func (s *Server) preferredDocumentSpeechSource(docID string, conn speechConnection, hasConfig bool, validKeys map[string]int64) (speechCacheSourceRef, bool) {
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return speechCacheSourceRef{}, false
	}
	manifest, ok := readSpeechManifestFromDir(dir)
	if !ok {
		return speechCacheSourceRef{}, false
	}
	var activeKey string
	if hasConfig && conn.valid() && conn.Revision != "" {
		activeKey = speechConfigKey(conn.speechConfig)
	}
	var verifiedCompleted []speechCacheManifestEntry
	for id, entry := range manifest.Entries {
		if !entry.Complete || len(entry.Keys) == 0 || !validSpeechPrefetchScope(entry.Scope) || id != speechManifestEntryID(entry.ConfigKey, entry.Scope) || speechConfigKey(entry.config()) != entry.ConfigKey {
			continue
		}
		allPresent := true
		for _, key := range entry.Keys {
			if _, found := validKeys[key]; !found || !validSpeechDigest(key) {
				allPresent = false
				break
			}
		}
		if allPresent {
			verifiedCompleted = append(verifiedCompleted, entry)
		}
	}
	if len(verifiedCompleted) > 0 {
		sort.Slice(verifiedCompleted, func(i, j int) bool {
			a, b := verifiedCompleted[i], verifiedCompleted[j]
			if a.ConfigKey != b.ConfigKey || a.CompletedAt != b.CompletedAt {
				return speechSourceBefore(a.ConfigKey, a.CompletedAt, b.ConfigKey, b.CompletedAt, activeKey, manifest.PreferredConfigKey)
			}
			return a.Scope < b.Scope
		})
		best := verifiedCompleted[0]
		return speechCacheSourceRef{
			Provider: best.Provider,
			BaseURL:  best.BaseURL,
			Model:    best.Model,
			Voice:    best.Voice,
			Scope:    best.Scope,
		}, true
	}
	if manifest.LastSource != nil && manifest.LastSource.Provider != "" {
		return *manifest.LastSource, true
	}
	return speechCacheSourceRef{}, false
}

func (s *Server) touchSpeechLastPlayed(docID string, gen uint64) {
	docIO := s.speechDocIO(docID)
	docIO.RLock()
	defer docIO.RUnlock()
	docIO.manifest.Lock()
	defer docIO.manifest.Unlock()
	nowTime := time.Now().UTC()
	s.speechCache.mu.Lock()
	blocked := s.speechCache.clearing[docID] != nil || s.speechCache.cacheGen[docID] != gen || nowTime.Sub(s.speechCache.lastTouched[docID]) < time.Minute
	s.speechCache.mu.Unlock()
	if blocked {
		return
	}
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return
	}
	manifest, _ := readSpeechManifestFromDir(dir)
	manifest.LastPlayedAt = nowTime.Format(time.RFC3339)
	if err := writeSpeechManifestToDir(dir, manifest, os.Rename); err != nil {
		s.diagnosticEvent(slog.LevelWarn, "speech.cache.write_failed", "documentId", docID, "phase", "last_played")
		return
	}
	s.speechCache.mu.Lock()
	if s.speechCache.lastTouched == nil {
		s.speechCache.lastTouched = make(map[string]time.Time)
	}
	s.speechCache.lastTouched[docID] = nowTime
	s.speechCache.mu.Unlock()
}

func parseSpeechTimestamp(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed, true
	}
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		return parsed, true
	}
	return time.Time{}, false
}

func knownDocumentLastOpenedAt(createdAt, lastOpenedAt, progress string) string {
	openedTime, ok := parseSpeechTimestamp(lastOpenedAt)
	if !ok {
		return ""
	}
	progress = strings.TrimSpace(progress)
	hasProgress := progress != "" && progress != "null"
	if hasProgress {
		return lastOpenedAt
	}
	if createdTime, ok := parseSpeechTimestamp(createdAt); ok && openedTime.Sub(createdTime) > time.Second {
		return lastOpenedAt
	}
	return ""
}

func latestSpeechActivity(a, b string) string {
	ta, oka := parseSpeechTimestamp(a)
	tb, okb := parseSpeechTimestamp(b)
	switch {
	case oka && okb:
		if tb.After(ta) {
			return b
		}
		return a
	case oka:
		return a
	case okb:
		return b
	default:
		return ""
	}
}

// The display and playback order is current, preferred, then newest.
// An empty current key is used when the caller already checked the active cache.
func speechSourceBefore(keyA, timeA, keyB, timeB, active, preferred string) bool {
	if keyA != keyB {
		if keyA == active || keyB == active {
			return keyA == active
		}
		if keyA == preferred || keyB == preferred {
			return keyA == preferred
		}
	}
	a, _ := parseSpeechTimestamp(timeA)
	b, _ := parseSpeechTimestamp(timeB)
	if !a.Equal(b) {
		return a.After(b)
	}
	return keyA < keyB
}

func (entry speechCacheManifestEntry) config() speechConfig {
	return speechConfig{Provider: entry.Provider, BaseURL: entry.BaseURL, Model: entry.Model, Voice: entry.Voice}
}

func (m speechCacheManifest) completedSources() []speechCacheManifestEntry {
	var sources []speechCacheManifestEntry
	for id, entry := range m.Entries {
		if !entry.Complete || len(entry.Keys) == 0 || !validSpeechPrefetchScope(entry.Scope) || id != speechManifestEntryID(entry.ConfigKey, entry.Scope) || speechConfigKey(entry.config()) != entry.ConfigKey {
			continue
		}
		sources = append(sources, entry)
	}
	sort.Slice(sources, func(i, j int) bool {
		a, b := sources[i], sources[j]
		return speechSourceBefore(a.ConfigKey, a.CompletedAt, b.ConfigKey, b.CompletedAt, "", m.PreferredConfigKey)
	})
	return sources
}

// Only the exact requested sentence may be reused. Never make a network
// request based on a cached endpoint, even if the local audio is corrupt.
func (s *Server) readOtherSpeechSource(docID string, active speechConfig, text string) ([]byte, string, bool) {
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return nil, "", false
	}
	manifest, ok := readSpeechManifestFromDir(dir)
	if !ok {
		return nil, "", false
	}
	current := speechConfigKey(active)
	completed := manifest.completedSources()
	for _, entry := range completed {
		if entry.ConfigKey == current {
			continue
		}
		entryCfg := entry.config()
		for _, model := range speechCandidateModels(entryCfg, manifest, true) {
			cand := entryCfg
			cand.Model = model
			key := speechCacheKey(cand, text)
			if !slices.Contains(entry.Keys, key) {
				continue
			}
			if data, kind, ok := s.readSpeechCache(docID, key); ok {
				return data, kind, true
			}
		}
	}
	// When no completed full-document source exists yet (e.g. a prefetch was
	// paused/canceled partway through), reuse verified clips from the
	// document's most recent prefetch source without issuing upstream calls.
	if len(completed) == 0 && manifest.LastSource != nil && manifest.LastSource.Provider != "" {
		lastCfg := manifest.LastSource.config()
		if speechConfigKey(lastCfg) != current {
			for _, model := range speechCandidateModels(lastCfg, manifest, true) {
				cand := lastCfg
				cand.Model = model
				key := speechCacheKey(cand, text)
				if data, kind, ok := s.readSpeechCache(docID, key); ok {
					return data, kind, true
				}
			}
		}
	}
	return nil, "", false
}

func (s *Server) speechCacheLibrarySummary(ctx context.Context) (speechCacheLibrarySummary, error) {
	summary := speechCacheLibrarySummary{
		Documents: []speechCacheDocumentSummary{},
	}
	conn, cfgErr := s.loadSpeechConfig()
	activeValid := cfgErr == nil && conn.valid() && conn.Revision != ""
	var activeKey string
	if activeValid {
		activeKey = speechConfigKey(conn.speechConfig)
		summary.ActiveConfigKey = activeKey
		summary.ActiveProvider = conn.Provider
		summary.ActiveModel = conn.Model
		summary.ActiveVoice = conn.Voice
	}

	type docMeta struct {
		title        string
		library      string
		docType      string
		deletedAt    string
		createdAt    string
		lastOpenedAt string
		progress     string
	}
	docsByID := make(map[string]docMeta)
	rows, err := s.Store.DB.QueryContext(ctx, `SELECT id,title,library,type,deleted_at,created_at,last_opened_at,COALESCE(progress,'') FROM documents`)
	if err != nil {
		return summary, err
	}
	for rows.Next() {
		var id string
		var meta docMeta
		if scanErr := rows.Scan(&id, &meta.title, &meta.library, &meta.docType, &meta.deletedAt, &meta.createdAt, &meta.lastOpenedAt, &meta.progress); scanErr != nil {
			_ = rows.Close()
			return summary, scanErr
		}
		docsByID[id] = meta
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return summary, err
	}
	_ = rows.Close()

	candidateIDs := make(map[string]struct{})
	cacheRoot := filepath.Join(s.Store.Root, "cache")
	if info, err := os.Lstat(cacheRoot); err == nil && info.IsDir() {
		entries, _ := os.ReadDir(cacheRoot)
		for _, entry := range entries {
			if entry.IsDir() && safeSpeechDocumentID(entry.Name()) {
				candidateIDs[entry.Name()] = struct{}{}
			}
		}
	}
	runningDocs := make(map[string]bool)
	s.speechCache.mu.Lock()
	for docID, job := range s.speechCache.jobs {
		if job != nil && job.state == "running" {
			runningDocs[docID] = true
			candidateIDs[docID] = struct{}{}
		}
	}
	s.speechCache.mu.Unlock()

	for docID := range candidateIDs {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		meta, exists := docsByID[docID]
		if !exists {
			continue
		}
		stats, validKeys, ok := s.scanSpeechCacheDirCtx(ctx, docID)
		if !ok {
			return summary, ctx.Err()
		}
		running := runningDocs[docID]
		if stats.validFiles == 0 && stats.residualFiles == 0 && stats.diskBytes == 0 && !running {
			continue
		}
		dir, dirErr := s.speechCacheDirectory(docID, false)
		var manifest speechCacheManifest
		hasManifest := false
		if dirErr == nil {
			manifest, hasManifest = readSpeechManifestFromDir(dir)
		}
		entrySummaries := make([]speechCacheEntrySummary, 0, len(manifest.Entries))
		readyScopes := make([]string, 0)
		readyCompletedAt := ""
		var ready speechCacheEntrySummary
		if hasManifest {
			for entryID, entry := range manifest.Entries {
				if !validSpeechPrefetchScope(entry.Scope) || entry.ConfigKey != speechConfigKey(entry.config()) || entryID != speechManifestEntryID(entry.ConfigKey, entry.Scope) {
					continue
				}
				present := 0
				var bytes int64
				for _, key := range entry.Keys {
					if size, found := validKeys[key]; found && validSpeechDigest(key) {
						present++
						bytes += size
					}
				}
				verified := len(entry.Keys) > 0 && present == len(entry.Keys)
				matchesActive := activeValid && entry.ConfigKey == activeKey
				entrySummaries = append(entrySummaries, speechCacheEntrySummary{
					ConfigKey:           entry.ConfigKey,
					Provider:            entry.Provider,
					BaseURL:             entry.BaseURL,
					Model:               entry.Model,
					Voice:               entry.Voice,
					Scope:               entry.Scope,
					Complete:            entry.Complete,
					Verified:            verified,
					MatchesActiveConfig: matchesActive,
					SentenceCount:       entry.SentenceCount,
					PresentFiles:        present,
					Bytes:               bytes,
					CompletedAt:         entry.CompletedAt,
				})
			}
			sort.Slice(entrySummaries, func(i, j int) bool {
				a, b := entrySummaries[i], entrySummaries[j]
				if a.ConfigKey != b.ConfigKey || a.CompletedAt != b.CompletedAt {
					return speechSourceBefore(a.ConfigKey, a.CompletedAt, b.ConfigKey, b.CompletedAt, activeKey, manifest.PreferredConfigKey)
				}
				return entrySummaries[i].Scope < entrySummaries[j].Scope
			})
			for _, entry := range entrySummaries {
				if !entry.Complete || !entry.Verified {
					continue
				}
				if ready.ConfigKey == "" {
					ready = entry
				}
				if entry.ConfigKey == ready.ConfigKey {
					readyScopes = append(readyScopes, entry.Scope)
					readyCompletedAt = latestSpeechActivity(readyCompletedAt, entry.CompletedAt)
				}
			}
			sort.Strings(readyScopes)
		}
		knownOpened := knownDocumentLastOpenedAt(meta.createdAt, meta.lastOpenedAt, meta.progress)
		lastActivity := latestSpeechActivity(knownOpened, manifest.LastPlayedAt)
		docSummary := speechCacheDocumentSummary{
			DocumentID:           docID,
			Title:                meta.title,
			Library:              meta.library,
			Type:                 meta.docType,
			Trashed:              meta.deletedAt != "",
			ReadyForActiveConfig: ready.MatchesActiveConfig,
			ReadyAnyConfig:       ready.ConfigKey != "",
			ReadyProvider:        ready.Provider,
			ReadyVoice:           ready.Voice,
			ReadyModel:           ready.Model,
			ReadyScopes:          readyScopes,
			ReadyCompletedAt:     readyCompletedAt,
			Unverified:           stats.validFiles > 0 && len(entrySummaries) == 0,
			Running:              running,
			CacheFiles:           stats.validFiles,
			CacheBytes:           stats.validBytes,
			DiskBytes:            stats.diskBytes,
			ResidualFiles:        stats.residualFiles,
			LastOpenedAt:         knownOpened,
			LastPlayedAt:         manifest.LastPlayedAt,
			LastActivityAt:       lastActivity,
			Entries:              entrySummaries,
		}
		summary.Documents = append(summary.Documents, docSummary)
		summary.TotalFiles += stats.validFiles
		summary.TotalBytes += stats.diskBytes
	}
	sort.Slice(summary.Documents, func(i, j int) bool {
		if summary.Documents[i].DiskBytes != summary.Documents[j].DiskBytes {
			return summary.Documents[i].DiskBytes > summary.Documents[j].DiskBytes
		}
		return summary.Documents[i].Title < summary.Documents[j].Title
	})
	summary.TotalDocuments = len(summary.Documents)
	return summary, nil
}

func (s *Server) deleteSpeechCacheTargets(ctx context.Context, targets []speechCacheDeleteTarget, playing map[string]bool) speechCacheBatchDeleteResult {
	result := speechCacheBatchDeleteResult{
		Failed: []speechCacheDeleteFailure{},
	}
	for _, target := range targets {
		if ctx.Err() != nil {
			break
		}
		if playing[target.DocumentID] {
			result.Failed = append(result.Failed, speechCacheDeleteFailure{
				DocumentID: target.DocumentID,
				ConfigKey:  target.ConfigKey,
				Scope:      target.Scope,
				ReasonCode: "playing",
				Message:    "正在朗读中，已跳过",
			})
			continue
		}
		removedFiles, removedBytes, failure := s.deleteOneSpeechCacheTarget(target)
		result.RemovedFiles += removedFiles
		result.RemovedBytes += removedBytes
		if failure != nil {
			result.Failed = append(result.Failed, *failure)
			continue
		}
		result.DeletedCount++
	}
	return result
}

func (s *Server) deleteOneSpeechCacheTarget(target speechCacheDeleteTarget) (int, int64, *speechCacheDeleteFailure) {
	docID := target.DocumentID
	failure := func(reason, message string) *speechCacheDeleteFailure {
		return &speechCacheDeleteFailure{DocumentID: docID, ConfigKey: target.ConfigKey, Scope: target.Scope, ReasonCode: reason, Message: message}
	}
	busy := func() *speechCacheDeleteFailure {
		s.speechCache.mu.Lock()
		defer s.speechCache.mu.Unlock()
		if s.speechCache.clearing[docID] != nil {
			return failure("clearing", "语音缓存正在清理，已跳过")
		}
		job := s.speechCache.jobs[docID]
		if (job != nil && job.state == "running") || len(s.speechCache.active[docID]) > 0 {
			return failure("downloading", "正在预下载或合成中，已跳过")
		}
		return nil
	}
	if skip := busy(); skip != nil {
		return 0, 0, skip
	}
	docIO := s.speechDocIO(docID)
	docIO.Lock()
	defer docIO.Unlock()
	if skip := busy(); skip != nil {
		return 0, 0, skip
	}
	invalidate := func() {
		s.speechCache.mu.Lock()
		defer s.speechCache.mu.Unlock()
		if s.speechCache.cacheGen == nil {
			s.speechCache.cacheGen = make(map[string]uint64)
		}
		s.speechCache.cacheGen[docID]++
		delete(s.speechCache.jobs, docID)
		delete(s.speechCache.lastTouched, docID)
		delete(s.speechCache.recordedModels, docID)
		delete(s.speechCache.recordedSource, docID)
	}
	dir, err := s.speechCacheDirectory(docID, false)
	if errors.Is(err, os.ErrNotExist) {
		if target.ConfigKey != "" {
			return 0, 0, failure("not_found", "未找到对应的缓存记录")
		}
		invalidate()
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, &speechCacheDeleteFailure{
			DocumentID: docID,
			ConfigKey:  target.ConfigKey,
			Scope:      target.Scope,
			ReasonCode: "io_error",
			Message:    "无法访问语音缓存目录",
		}
	}

	if target.ConfigKey == "" {
		stats, _, _ := s.scanSpeechCacheDirCtx(context.Background(), docID)
		if err := os.RemoveAll(dir); err != nil {
			return 0, 0, &speechCacheDeleteFailure{
				DocumentID: docID,
				ReasonCode: "io_error",
				Message:    "无法删除语音缓存",
			}
		}
		invalidate()
		return stats.validFiles + stats.residualFiles, stats.diskBytes, nil
	}

	// Scoped entry delete: remove only unreferenced keys for (configKey, scope).
	manifest, hasManifest := readSpeechManifestFromDir(dir)
	entryID := speechManifestEntryID(target.ConfigKey, target.Scope)
	entry, found := manifest.Entries[entryID]
	if !hasManifest || !found {
		return 0, 0, &speechCacheDeleteFailure{
			DocumentID: docID,
			ConfigKey:  target.ConfigKey,
			Scope:      target.Scope,
			ReasonCode: "not_found",
			Message:    "未找到对应的缓存记录",
		}
	}
	// Validate every key before removing anything. A corrupt sibling must
	// not hide a shared reference, including on case-insensitive filesystems.
	for id, item := range manifest.Entries {
		if id != speechManifestEntryID(item.ConfigKey, item.Scope) || speechConfigKey(item.config()) != item.ConfigKey || !validSpeechPrefetchScope(item.Scope) {
			return 0, 0, failure("invalid_manifest", "缓存清单无效")
		}
		for _, key := range item.Keys {
			if !validSpeechDigest(key) {
				return 0, 0, failure("invalid_manifest", "缓存清单无效")
			}
		}
	}
	delete(manifest.Entries, entryID)
	if sources := manifest.completedSources(); len(sources) > 0 {
		manifest.PreferredConfigKey = sources[0].ConfigKey
		if manifest.LastSource != nil && speechConfigKey(manifest.LastSource.config()) == target.ConfigKey {
			best := sources[0]
			manifest.LastSource = &speechCacheSourceRef{
				Provider:  best.Provider,
				BaseURL:   best.BaseURL,
				Model:     best.Model,
				Voice:     best.Voice,
				Scope:     best.Scope,
				UpdatedAt: best.CompletedAt,
			}
		}
	} else {
		manifest.PreferredConfigKey = ""
		if manifest.LastSource != nil && speechConfigKey(manifest.LastSource.config()) == target.ConfigKey {
			manifest.LastSource = nil
		}
	}
	keepKeys := make(map[string]bool)
	for _, remaining := range manifest.Entries {
		for _, key := range remaining.Keys {
			keepKeys[key] = true
		}
	}
	removedFiles := 0
	var removedBytes int64
	for _, key := range entry.Keys {
		if keepKeys[key] {
			continue
		}
		for _, suffix := range []string{".mp3", ".mp3.meta", ".wav", ".wav.meta"} {
			path := filepath.Join(dir, key+suffix)
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil || !info.Mode().IsRegular() || os.Remove(path) != nil {
				return removedFiles, removedBytes, failure("io_error", "无法删除语音缓存文件")
			}
			if !strings.HasSuffix(suffix, ".meta") {
				removedFiles++
			}
			removedBytes += info.Size()
		}
	}
	invalidate()
	// Never recursively remove unlisted content for a scoped request.
	if len(manifest.Entries) == 0 {
		if files, err := os.ReadDir(dir); err == nil && len(files) == 1 && files[0].Name() == speechManifestFile {
			if os.Remove(filepath.Join(dir, speechManifestFile)) != nil || os.Remove(dir) != nil {
				return removedFiles, removedBytes, failure("io_error", "无法删除语音缓存清单")
			}
			return removedFiles, removedBytes, nil
		}
	}
	if err := writeSpeechManifestToDir(dir, manifest, os.Rename); err != nil {
		return removedFiles, removedBytes, failure("io_error", "已清理音频文件，但更新缓存清单失败")
	}
	return removedFiles, removedBytes, nil
}

func (s *Server) finishSpeechFlight(key string, flight *speechFlight, result speechSynthResult, writeErr error) {
	s.speechCache.mu.Lock()
	flight.cancel()
	flight.result = result
	flight.writeErr = writeErr
	if s.speechCache.flights[key] == flight {
		delete(s.speechCache.flights, key)
	}
	if group := s.speechCache.active[flight.docID]; group != nil {
		delete(group, flight)
		if len(group) == 0 {
			delete(s.speechCache.active, flight.docID)
		}
	}
	close(flight.done)
	s.speechCache.mu.Unlock()
}

// synthesizeCachedSpeech shares one upstream call among live waiters.
// Each flight is registered in documentTasks so deletion, trash, and Server.Close
// cancel and join it before removing cache files. Each caller retains independent
// cancellation; the last departing waiter cancels the flight immediately.
func (s *Server) synthesizeCachedSpeech(ctx context.Context, docID string, conn speechConnection, text string, bypassCache bool, priority speechPriority) (speechSynthResult, bool, error) {
	res, cached, _, _, err := s.synthesizeCachedSpeechResolved(ctx, docID, conn, text, bypassCache, priority, "")
	return res, cached, err
}

func (s *Server) synthesizeCachedSpeechResolved(ctx context.Context, docID string, conn speechConnection, text string, bypassCache bool, priority speechPriority, prefetchScope string) (speechSynthResult, bool, string, string, error) {
	if !safeSpeechDocumentID(docID) {
		return speechSynthResult{}, false, "", "", errors.New("invalid document id")
	}
	// Pre-register a document task for any flight we may start, before taking
	// docIO / speechCache.mu, keeping lock order strictly documentMu -> docIO -> mu.
	flightDocCtx, finishFlightTask, docStatus, _, _ := s.beginSpeechDocumentTask(context.Background(), docID)
	if docStatus != 0 {
		return speechSynthResult{reason: "canceled", canceled: true}, false, "", "", errSpeechDocumentUnavailable
	}
	releasePreTask := true
	defer func() {
		if releasePreTask {
			finishFlightTask()
		}
	}()

	pool := s.speechPoolFor(conn.speechConfig)
	docIO := s.speechDocIO(docID)
	docIO.RLock()
	s.speechCache.mu.Lock()
	if s.speechCache.clearing[docID] != nil {
		s.speechCache.mu.Unlock()
		docIO.RUnlock()
		return speechSynthResult{reason: "canceled", canceled: true}, false, "", "", errSpeechCacheClearing
	}
	gen := s.speechCache.cacheGen[docID]
	s.speechCache.mu.Unlock()
	key := speechCacheKey(conn.speechConfig, text)
	if !bypassCache {
		if matchedKey, matchedModel, audio, mediaType, ok := s.readSpeechCacheForConfig(docID, conn.speechConfig, text); ok {
			docIO.RUnlock()
			return speechSynthResult{audio: audio, mediaType: mediaType, reason: "success"}, true, matchedKey, matchedModel, nil
		}
		if priority == speechPriorityHigh {
			if audio, mediaType, ok := s.readOtherSpeechSource(docID, conn.speechConfig, text); ok {
				docIO.RUnlock()
				return speechSynthResult{audio: audio, mediaType: mediaType, reason: "success"}, true, "", "", nil
			}
		}
	}
	if conn.missingKey() {
		docIO.RUnlock()
		return speechSynthResult{httpStatus: 400, reason: "missing_key", message: "请先填写朗读 API Key"}, false, "", "", nil
	}
	flightKey := docID + ":" + key
	s.speechCache.mu.Lock()
	if s.speechCache.clearing[docID] != nil {
		s.speechCache.mu.Unlock()
		docIO.RUnlock()
		return speechSynthResult{reason: "canceled", canceled: true}, false, "", "", errSpeechCacheClearing
	}
	if !bypassCache {
		if audio, mediaType, ok := s.readSpeechCache(docID, key); ok {
			s.speechCache.mu.Unlock()
			docIO.RUnlock()
			return speechSynthResult{audio: audio, mediaType: mediaType, reason: "success"}, true, key, conn.Model, nil
		}
	}
	if s.speechCache.flights == nil {
		s.speechCache.flights = make(map[string]*speechFlight)
	}
	if s.speechCache.active == nil {
		s.speechCache.active = make(map[string]map[*speechFlight]struct{})
	}
	flight := s.speechCache.flights[flightKey]
	start := false
	if flight == nil {
		// Use a cancel-only outer context so conn.synthesize owns the timeout
		// and never confuses DeadlineExceeded with caller cancellation.
		flightCtx, cancel := context.WithCancel(flightDocCtx)
		flight = &speechFlight{ticket: speechPoolWaiter{priority: priority}, docID: docID, ctx: flightCtx, cancel: cancel, done: make(chan struct{})}
		s.speechCache.flights[flightKey] = flight
		if s.speechCache.active[docID] == nil {
			s.speechCache.active[docID] = make(map[*speechFlight]struct{})
		}
		s.speechCache.active[docID][flight] = struct{}{}
		start = true
		releasePreTask = false
	}
	flight.waiters++
	s.speechCache.mu.Unlock()
	docIO.RUnlock()
	if !start && priority == speechPriorityHigh {
		pool.promote(&flight.ticket)
	}
	if start {
		go func() {
			defer finishFlightTask()
			result := speechSynthResult{reason: "canceled", canceled: true}
			if pool.acquireWaiter(flight.ctx, &flight.ticket) {
				result = conn.synthesize(flight.ctx, text)
				pool.release()
			}
			var writeErr error
			if !result.canceled && result.httpStatus == 0 {
				if flight.ctx.Err() != nil {
					result = speechSynthResult{upstreamStatus: result.upstreamStatus, reason: "canceled", canceled: true}
				} else {
					writeErr = s.writeSpeechCache(flight.ctx, docID, key, gen, result.audio, result.mediaType)
					if errors.Is(writeErr, context.Canceled) {
						result = speechSynthResult{upstreamStatus: result.upstreamStatus, reason: "canceled", canceled: true}
						writeErr = nil
					} else if writeErr == nil {
						s.recordSpeechObservedWrite(flight.ctx, docID, gen, conn.speechConfig, priority == speechPriorityLow, prefetchScope)
					}
				}
			}
			if result.canceled && writeErr == nil {
				if flightDocCtx.Err() != nil {
					writeErr = errSpeechDocumentUnavailable
				} else {
					s.speechCache.mu.Lock()
					clearing := s.speechCache.clearing[docID] != nil || s.speechCache.cacheGen[docID] != gen
					s.speechCache.mu.Unlock()
					if clearing {
						writeErr = errSpeechCacheClearing
					}
				}
			}
			s.finishSpeechFlight(flightKey, flight, result, writeErr)
		}()
	}

	select {
	case <-flight.done:
		s.speechCache.mu.Lock()
		if flight.waiters > 0 {
			flight.waiters--
		}
		result, writeErr := flight.result, flight.writeErr
		s.speechCache.mu.Unlock()
		return result, false, key, conn.Model, writeErr
	case <-ctx.Done():
		s.speechCache.mu.Lock()
		if flight.waiters > 0 {
			flight.waiters--
		}
		last := flight.waiters == 0
		if last {
			if s.speechCache.flights[flightKey] == flight {
				delete(s.speechCache.flights, flightKey)
			}
			flight.cancel()
		}
		s.speechCache.mu.Unlock()
		// A prefetch cancellation joins only its own last flight, never a shared playback.
		if last && priority == speechPriorityLow {
			<-flight.done
		}
		if flightDocCtx.Err() != nil {
			return speechSynthResult{reason: "canceled", canceled: true}, false, "", "", errSpeechDocumentUnavailable
		}
		return speechSynthResult{reason: "canceled", canceled: true}, false, "", "", nil
	}
}
