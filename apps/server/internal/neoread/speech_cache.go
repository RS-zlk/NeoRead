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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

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
	docID    string
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	waiters  int
	result   speechSynthResult
	writeErr error
}

type speechCacheState struct {
	mu       sync.Mutex
	flights  map[string]*speechFlight
	active   map[string]map[*speechFlight]struct{}
	cacheGen map[string]uint64
	docLocks map[string]*sync.RWMutex
	jobs     map[string]*speechPrefetchJob
	clearing map[string]chan struct{}
}

func (s *Server) speechDocIO(docID string) *sync.RWMutex {
	s.speechCache.mu.Lock()
	defer s.speechCache.mu.Unlock()
	if s.speechCache.docLocks == nil {
		s.speechCache.docLocks = make(map[string]*sync.RWMutex)
	}
	lock := s.speechCache.docLocks[docID]
	if lock == nil {
		lock = &sync.RWMutex{}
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

func writePrivateAtomicFile(dir, finalPath string, data []byte) error {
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
	return os.Rename(tmpPath, finalPath)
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
	if err := writePrivateAtomicFile(dir, finalPath, audio); err != nil {
		return err
	}
	sum := sha256.Sum256(audio)
	meta := []byte(fmt.Sprintf("v1 %d %s\n", len(audio), hex.EncodeToString(sum[:])))
	if err := writePrivateAtomicFile(dir, finalPath+".meta", meta); err != nil {
		_ = os.Remove(finalPath)
		return err
	}
	otherPath := filepath.Join(dir, key+map[bool]string{true: ".mp3", false: ".wav"}[ext == ".wav"])
	_ = os.Remove(otherPath)
	_ = os.Remove(otherPath + ".meta")
	return nil
}

func (s *Server) speechCacheStatsCtx(ctx context.Context, docID string) (speechCacheDiskStats, bool) {
	if ctx != nil && ctx.Err() != nil {
		return speechCacheDiskStats{}, false
	}
	dir, err := s.speechCacheDirectory(docID, false)
	if err != nil {
		return speechCacheDiskStats{}, true
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return speechCacheDiskStats{}, true
	}
	var stats speechCacheDiskStats
	for _, entry := range entries {
		if ctx != nil && ctx.Err() != nil {
			return speechCacheDiskStats{}, false
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".tmp-") {
			continue
		}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if _, isAudio := speechExtensionMediaType(filepath.Ext(name)); isAudio {
			stats.diskBytes += info.Size()
			if _, ok := validSpeechCacheFile(path); ok {
				if wantSize, _, ok := readSpeechCacheMeta(path); ok && wantSize == info.Size() {
					stats.validFiles++
					stats.validBytes += info.Size()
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
	return stats, true
}

func (s *Server) speechCacheStats(docID string) (files int, totalBytes int64) {
	stats, _ := s.speechCacheStatsCtx(context.Background(), docID)
	return stats.validFiles, stats.validBytes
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
func (s *Server) synthesizeCachedSpeech(ctx context.Context, docID string, conn speechConnection, text string, bypassCache bool) (speechSynthResult, bool, error) {
	if !safeSpeechDocumentID(docID) {
		return speechSynthResult{}, false, errors.New("invalid document id")
	}
	// Pre-register a document task for any flight we may start, before taking
	// docIO / speechCache.mu, keeping lock order strictly documentMu -> docIO -> mu.
	flightDocCtx, finishFlightTask, docStatus, _, _ := s.beginSpeechDocumentTask(context.Background(), docID)
	if docStatus != 0 {
		return speechSynthResult{reason: "canceled", canceled: true}, false, errSpeechDocumentUnavailable
	}
	releasePreTask := true
	defer func() {
		if releasePreTask {
			finishFlightTask()
		}
	}()

	docIO := s.speechDocIO(docID)
	docIO.RLock()
	s.speechCache.mu.Lock()
	if s.speechCache.clearing[docID] != nil {
		s.speechCache.mu.Unlock()
		docIO.RUnlock()
		return speechSynthResult{reason: "canceled", canceled: true}, false, errSpeechCacheClearing
	}
	gen := s.speechCache.cacheGen[docID]
	s.speechCache.mu.Unlock()
	key := speechCacheKey(conn.speechConfig, text)
	if !bypassCache {
		if audio, mediaType, ok := s.readSpeechCache(docID, key); ok {
			docIO.RUnlock()
			return speechSynthResult{audio: audio, mediaType: mediaType, reason: "success"}, true, nil
		}
	}
	flightKey := docID + ":" + key
	s.speechCache.mu.Lock()
	if s.speechCache.clearing[docID] != nil {
		s.speechCache.mu.Unlock()
		docIO.RUnlock()
		return speechSynthResult{reason: "canceled", canceled: true}, false, errSpeechCacheClearing
	}
	if !bypassCache {
		if audio, mediaType, ok := s.readSpeechCache(docID, key); ok {
			s.speechCache.mu.Unlock()
			docIO.RUnlock()
			return speechSynthResult{audio: audio, mediaType: mediaType, reason: "success"}, true, nil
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
		flight = &speechFlight{docID: docID, ctx: flightCtx, cancel: cancel, done: make(chan struct{})}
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
	if start {
		go func() {
			defer finishFlightTask()
			result := conn.synthesize(flight.ctx, text)
			var writeErr error
			if !result.canceled && result.httpStatus == 0 {
				if flight.ctx.Err() != nil {
					result = speechSynthResult{upstreamStatus: result.upstreamStatus, reason: "canceled", canceled: true}
				} else {
					writeErr = s.writeSpeechCache(flight.ctx, docID, key, gen, result.audio, result.mediaType)
					if errors.Is(writeErr, context.Canceled) {
						result = speechSynthResult{upstreamStatus: result.upstreamStatus, reason: "canceled", canceled: true}
						writeErr = nil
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
		return result, false, writeErr
	case <-ctx.Done():
		s.speechCache.mu.Lock()
		if flight.waiters > 0 {
			flight.waiters--
		}
		if flight.waiters == 0 {
			if s.speechCache.flights[flightKey] == flight {
				delete(s.speechCache.flights, flightKey)
			}
			flight.cancel()
		}
		s.speechCache.mu.Unlock()
		if flightDocCtx.Err() != nil {
			return speechSynthResult{reason: "canceled", canceled: true}, false, errSpeechDocumentUnavailable
		}
		return speechSynthResult{reason: "canceled", canceled: true}, false, nil
	}
}
