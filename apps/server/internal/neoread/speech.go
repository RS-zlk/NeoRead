package neoread

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type speechConfig struct {
	Provider string `json:"provider"`
	BaseURL  string `json:"baseUrl"`
	Model    string `json:"model"`
	Voice    string `json:"voice"`
	Revision string `json:"revision"`
}

type speechProfile struct {
	speechConfig
	Key    string         `json:"key"`
	Recent []speechOption `json:"recent,omitempty"`
}

type speechConnection struct {
	speechProfile
	Profiles map[string]speechProfile `json:"profiles,omitempty"`
}

type publicSpeechProfile struct {
	speechConfig
	HasKey bool           `json:"hasKey"`
	Recent []speechOption `json:"recent,omitempty"`
}

func (profile speechProfile) public() publicSpeechProfile {
	return publicSpeechProfile{profile.speechConfig, profile.Key != "", profile.Recent}
}

func (conn speechConnection) profile(provider, base string) speechProfile {
	profile := conn.Profiles[provider]
	if conn.Provider == provider {
		profile = conn.speechProfile
	}
	if profile.Provider != provider || profile.BaseURL != base {
		return speechProfile{}
	}
	return profile
}

func (conn speechConnection) profileByProvider(provider string) (speechProfile, bool) {
	provider = strings.TrimSpace(provider)
	if provider == "" || provider == conn.Provider {
		return conn.speechProfile, conn.valid() && conn.Revision != ""
	}
	profile, ok := conn.Profiles[provider]
	if !ok || profile.Provider != provider || !profile.valid() {
		return speechProfile{}, false
	}
	return profile, true
}

func (profile *speechProfile) remember(previous speechProfile, name *string) {
	labels := make(map[string]string)
	voices := []string{profile.Voice, previous.Voice}
	for _, option := range previous.Recent {
		voices = append(voices, option.ID)
		labels[option.ID] = option.Name
	}
	if name != nil {
		labels[profile.Voice] = *name
	}
	seen := map[string]bool{"": true}
	for _, voice := range voices {
		if !seen[voice] && len(profile.Recent) < 12 {
			profile.Recent = append(profile.Recent, speechOption{ID: voice, Name: labels[voice]})
			seen[voice] = true
		}
	}
}

func (s *Server) speechPath() string {
	return filepath.Join(s.Store.Root, "speech-connection.json")
}

func (s *Server) loadSpeechConfigUnlocked() (speechConnection, error) {
	var conn speechConnection
	data, err := os.ReadFile(s.speechPath())
	if errors.Is(err, os.ErrNotExist) {
		if runtime.GOOS == "windows" {
			conn.Provider = "windows"
		} else {
			conn.Provider, conn.BaseURL, conn.Model = "fish", "https://api.fish.audio", "s3-pro"
		}
		return conn, nil
	}
	if err != nil || json.Unmarshal(data, &conn) != nil || conn.Revision == "" {
		return speechConnection{}, errors.New("无法读取朗读设置")
	}
	return conn, nil
}

func (s *Server) loadSpeechConfig() (speechConnection, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()
	return s.loadSpeechConfigUnlocked()
}

func (s *Server) readSpeechConfig(w http.ResponseWriter) (speechConnection, bool) {
	conn, err := s.loadSpeechConfigUnlocked()
	if err != nil {
		fail(w, 500, "无法读取朗读设置")
		return speechConnection{}, false
	}
	return conn, true
}

func (conn speechConnection) respond(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	profiles := make(map[string]publicSpeechProfile)
	for name, profile := range conn.Profiles {
		profiles[name] = profile.public()
	}
	respond(w, 200, struct {
		publicSpeechProfile
		Profiles map[string]publicSpeechProfile `json:"profiles,omitempty"`
	}{conn.public(), profiles})
}

func (s *Server) getSpeechConfig(w http.ResponseWriter, r *http.Request) {
	s.configMu.Lock()
	conn, ok := s.readSpeechConfig(w)
	s.configMu.Unlock()
	if ok {
		conn.respond(w)
	}
}

var speechVoiceID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (cfg speechConfig) system() bool {
	return cfg.Provider == "macos" || cfg.Provider == "windows"
}

func (cfg speechConfig) local() bool {
	return cfg.system() || cfg.Provider == "piper" || cfg.Provider == "kokoro"
}

func (cfg speechConfig) validEndpoint() bool {
	switch cfg.Provider {
	case "macos":
		return runtime.GOOS == "darwin" && cfg.BaseURL == ""
	case "windows":
		return runtime.GOOS == "windows" && cfg.BaseURL == ""
	}
	if len(cfg.BaseURL) > 2048 || validateAPIURL(cfg.BaseURL) != nil || strings.Contains(cfg.BaseURL, "?") {
		return false
	}
	if cfg.local() {
		base, _ := url.Parse(cfg.BaseURL)
		switch base.Hostname() {
		case "localhost", "127.0.0.1", "::1":
		default:
			return false
		}
	}
	return cfg.local() || cfg.Provider == "fish" || cfg.Provider == "openai" || cfg.Provider == "elevenlabs"
}

func (cfg speechConfig) valid() bool {
	if !cfg.validEndpoint() || len(cfg.Voice) > 512 || strings.ContainsAny(cfg.Voice, "\r\n\x00") {
		return false
	}
	if cfg.Provider == "macos" {
		return cfg.Model == "" && !strings.HasPrefix(cfg.Voice, "-") && cfg.Voice != "?"
	}
	if cfg.Provider == "piper" || cfg.Provider == "windows" {
		return cfg.Model == ""
	}
	if cfg.Model == "" || len(cfg.Model) > 256 || strings.ContainsAny(cfg.Model, "\r\n\x00") {
		return false
	}
	switch cfg.Provider {
	case "fish":
		return true
	case "elevenlabs":
		return speechVoiceID.MatchString(cfg.Voice)
	case "openai", "kokoro":
		return cfg.Voice != ""
	}
	return false
}

func (profile *speechProfile) setKey(w http.ResponseWriter, key *string, saved string) bool {
	profile.Key = saved
	if key != nil {
		profile.Key = strings.TrimSpace(*key)
	}
	if (profile.local() && profile.Key != "") || len(profile.Key) > 4096 || strings.ContainsAny(profile.Key, "\r\n\x00") {
		fail(w, 400, "朗读密钥无效")
		return false
	}
	return true
}

func (profile speechProfile) missingKey() bool {
	base, _ := url.Parse(profile.BaseURL)
	return profile.Key == "" && (profile.Provider == "fish" || profile.Provider == "elevenlabs" || base.Hostname() == "api.openai.com")
}

func (profile speechProfile) ready(w http.ResponseWriter) bool {
	if profile.missingKey() {
		fail(w, 400, "请先填写朗读 API Key")
		return false
	}
	return true
}

func (s *Server) putSpeechConfig(w http.ResponseWriter, r *http.Request) {
	var input struct {
		speechConfig
		Key       *string `json:"key"`
		VoiceName *string `json:"voiceName"`
	}
	if !decode(w, r, &input) {
		return
	}
	input.BaseURL = strings.TrimRight(strings.TrimSpace(input.BaseURL), "/")
	input.Model = strings.TrimSpace(input.Model)
	input.Voice = strings.TrimSpace(input.Voice)
	if input.VoiceName != nil {
		*input.VoiceName = strings.TrimSpace(*input.VoiceName)
		if len(*input.VoiceName) > 512 || strings.ContainsAny(*input.VoiceName, "\r\n\x00") {
			fail(w, 400, "音色备注无效")
			return
		}
	}
	if !input.valid() {
		fail(w, 400, "请检查朗读地址、模型和音色。仅本机地址可以使用 HTTP。")
		return
	}
	s.configMu.Lock()
	if r.Context().Err() != nil {
		s.configMu.Unlock()
		return
	}
	old, ok := s.readSpeechConfig(w)
	if !ok {
		s.configMu.Unlock()
		return
	}
	if old.Revision != input.Revision {
		s.configMu.Unlock()
		failWithCode(w, 409, "朗读设置已更改，请重新打开", "speech_config_conflict")
		return
	}
	if old.Profiles == nil {
		old.Profiles = make(map[string]speechProfile)
	}
	if old.Revision != "" {
		old.Profiles[old.Provider] = old.speechProfile
	}
	previous := old.profile(input.Provider, input.BaseURL)
	delete(old.Profiles, input.Provider)
	conn := speechConnection{speechProfile: speechProfile{speechConfig: input.speechConfig}, Profiles: old.Profiles}
	if !conn.setKey(w, input.Key, previous.Key) {
		s.configMu.Unlock()
		return
	}
	conn.remember(previous, input.VoiceName)
	revisionChanged := old.Revision == "" || old.speechConfig != conn.speechConfig || old.Key != conn.Key
	if revisionChanged {
		conn.Revision = id()
	}
	data, err := json.Marshal(conn)
	if err != nil || atomicFile(s.speechPath(), data) != nil {
		s.configMu.Unlock()
		fail(w, 500, "无法保存朗读设置")
		return
	}
	if revisionChanged {
		s.cancelSpeechPrefetchesOnConfigChange(conn)
	}
	s.configMu.Unlock()
	conn.respond(w)
}

var speechClient = http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (profile speechProfile) authorize(req *http.Request) {
	if profile.Provider == "elevenlabs" {
		req.Header.Set("xi-api-key", profile.Key)
	} else if !profile.local() && profile.Key != "" {
		req.Header.Set("Authorization", "Bearer "+profile.Key)
	}
}

func (conn speechConnection) request(ctx context.Context, text string) (*http.Request, error) {
	endpoint := conn.BaseURL + "/audio/speech"
	body := map[string]string{"model": conn.Model, "voice": conn.Voice, "input": text, "response_format": "mp3"}
	switch conn.Provider {
	case "fish":
		endpoint = strings.TrimSuffix(conn.BaseURL, "/v1") + "/v1/tts"
		body = map[string]string{"text": text, "format": "mp3", "latency": "balanced"}
		if conn.Voice != "" {
			body["reference_id"] = conn.Voice
		}
	case "elevenlabs":
		endpoint = strings.TrimSuffix(conn.BaseURL, "/v1") + "/v1/text-to-speech/" + conn.Voice
		body = map[string]string{"text": text, "model_id": conn.Model}
	case "piper":
		endpoint = conn.BaseURL
		body = map[string]string{"text": text}
		if conn.Voice != "" {
			body["voice"] = conn.Voice
		}
	case "kokoro":
		body["response_format"] = "wav"
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	conn.authorize(req)
	if conn.Provider == "fish" {
		req.Header.Set("model", conn.Model)
	}
	return req, nil
}

const maxSpeechAudio = 12 << 20

var speechSynthTimeout = 60 * time.Second

func speechLanguage(text string) string {
	if strings.ContainsFunc(text, func(char rune) bool { return unicode.Is(unicode.Han, char) }) {
		return "zh"
	}
	return "en"
}

type speechSynthResult struct {
	audio          []byte
	mediaType      string
	httpStatus     int
	upstreamStatus int
	reason         string
	message        string
	canceled       bool
}

func (conn speechConnection) synthesize(parent context.Context, text string) speechSynthResult {
	ctx, cancel := context.WithTimeout(parent, speechSynthTimeout)
	defer cancel()
	var audio []byte
	var response *http.Response
	var err error
	if conn.system() {
		audio, err = systemSpeech(ctx, conn.Voice, text)
	} else {
		req, requestErr := conn.request(ctx, text)
		if requestErr != nil {
			return speechSynthResult{httpStatus: 400, reason: "invalid_endpoint", message: "朗读地址无效"}
		}
		response, err = speechClient.Do(req)
	}
	mediaType := "audio/mpeg"
	upstreamStatus := 0
	var expectedLength int64 = -1
	if response != nil && err == nil {
		defer response.Body.Close()
		upstreamStatus = response.StatusCode
		expectedLength = response.ContentLength
		if upstreamStatus != http.StatusOK {
			switch upstreamStatus {
			case 401, 403:
				return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "upstream_status", message: "朗读服务拒绝访问，请检查 API Key 和模型权限"}
			case 402:
				return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "upstream_status", message: "朗读服务余额不足，请检查账户额度或切换模型"}
			case 429:
				return speechSynthResult{httpStatus: 429, upstreamStatus: upstreamStatus, reason: "upstream_status", message: "朗读服务限流或额度不足"}
			default:
				return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "upstream_status", message: "朗读请求失败，请检查地址、模型和音色"}
			}
		}
		kind, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
		if !strings.HasPrefix(kind, "audio/") && kind != "application/octet-stream" {
			return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "content_type", message: "朗读服务未返回音频"}
		}
		if kind == "audio/wav" || kind == "audio/x-wav" || kind == "audio/wave" {
			mediaType = "audio/wav"
		}
		audio, err = io.ReadAll(io.LimitReader(response.Body, maxSpeechAudio+1))
	}
	if err != nil {
		switch {
		case errors.Is(parent.Err(), context.Canceled):
			return speechSynthResult{upstreamStatus: upstreamStatus, reason: "canceled", canceled: true}
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
			return speechSynthResult{httpStatus: 504, upstreamStatus: upstreamStatus, reason: "timeout", message: "朗读服务超时"}
		case conn.Provider == "windows":
			return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "system_voice", message: "Windows 系统语音合成失败，请检查是否已安装所选音色，或将音色名称留空"}
		case conn.Provider == "macos":
			return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "system_voice", message: "系统语音合成失败，请检查 macOS 是否已安装所选音色"}
		default:
			return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "network", message: "无法连接朗读服务，请检查网络和地址"}
		}
	}
	if len(audio) == 0 || len(audio) > maxSpeechAudio {
		return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "audio_size", message: "朗读音频为空或过大"}
	}
	if expectedLength > 0 && int64(len(audio)) < expectedLength {
		return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "truncated_audio", message: "朗读音频传输不完整"}
	}
	if len(audio) > 12 && string(audio[:4]) == "RIFF" && string(audio[8:12]) == "WAVE" {
		mediaType = "audio/wav"
	} else if mediaType == "audio/wav" || (len(audio) == 12 && string(audio[:4]) == "RIFF" && string(audio[8:12]) == "WAVE") {
		return speechSynthResult{httpStatus: 502, upstreamStatus: upstreamStatus, reason: "invalid_audio", message: "朗读音频格式无效"}
	}
	return speechSynthResult{audio: audio, mediaType: mediaType, upstreamStatus: upstreamStatus, reason: "success"}
}

func (s *Server) synthesizeSpeech(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Revision    string          `json:"revision"`
		Text        string          `json:"text"`
		DocumentID  json.RawMessage `json:"documentId,omitempty"`
		BypassCache json.RawMessage `json:"bypassCache,omitempty"`
	}
	if !decodeWithLimit(w, r, &input, 1<<20) {
		return
	}
	var docID string
	if len(input.DocumentID) > 0 {
		if json.Unmarshal(input.DocumentID, &docID) != nil || !safeSpeechDocumentID(docID) {
			fail(w, 400, "无效的文档编号")
			return
		}
	}
	var bypassCache bool
	if len(input.BypassCache) > 0 {
		var parsed *bool
		if json.Unmarshal(input.BypassCache, &parsed) != nil || parsed == nil {
			fail(w, 400, "无效的请求内容")
			return
		}
		bypassCache = *parsed
	}
	if utf8.RuneCountInString(input.Text) > 1000 {
		fail(w, 400, "朗读文本为空或过长")
		return
	}
	input.Text = strings.TrimSpace(input.Text)
	if input.Text == "" || utf8.RuneCountInString(input.Text) > 1000 {
		fail(w, 400, "朗读文本为空或过长")
		return
	}
	conn, ok := s.readSpeechConfig(w)
	if !ok {
		return
	}
	if !conn.valid() || conn.Revision == "" || conn.Revision != input.Revision {
		failWithCode(w, 409, "请重新打开并确认朗读设置", "speech_config_conflict")
		return
	}
	if (docID == "" || bypassCache) && !conn.ready(w) {
		return
	}
	ctx := r.Context()
	if docID != "" {
		var doneTask func()
		var status int
		var msg, code string
		ctx, doneTask, status, msg, code = s.beginSpeechDocumentTask(r.Context(), docID)
		if status != 0 {
			failWithCode(w, status, msg, code)
			return
		}
		defer doneTask()
	}
	effectiveConn := conn
	if docID != "" && !bypassCache {
		effectiveConn = s.playbackSpeechConnection(docID, conn)
	}
	started := time.Now()
	rid := requestID(r.Context())
	s.diagnosticEvent(slog.LevelInfo, "speech.start", "requestId", rid, "provider", effectiveConn.Provider)
	status, reason, cached := 0, "network", false
	defer func() {
		level := slog.LevelError
		if reason == "success" || reason == "canceled" {
			level = slog.LevelInfo
		}
		s.diagnosticEvent(level, "speech.finish", "requestId", rid, "provider", effectiveConn.Provider, "upstreamStatus", status, "reasonCode", reason, "cached", cached, "durationMs", time.Since(started).Milliseconds())
	}()
	var res speechSynthResult
	var writeErr error
	var gen uint64
	if docID != "" {
		gen = s.speechCacheGeneration(docID)
		res, cached, writeErr = s.synthesizeCachedSpeech(ctx, docID, effectiveConn, input.Text, bypassCache, speechPriorityHigh)
		if writeErr != nil && !errors.Is(writeErr, errSpeechCacheClearing) && !errors.Is(writeErr, errSpeechDocumentUnavailable) {
			s.diagnosticEvent(slog.LevelWarn, "speech.cache.write_failed", "requestId", rid, "documentId", docID, "provider", effectiveConn.Provider)
		}
	} else {
		res = s.synthesizeWithPriority(ctx, effectiveConn, input.Text, speechPriorityHigh)
	}
	status = res.upstreamStatus
	reason = res.reason
	if errors.Is(writeErr, errSpeechCacheClearing) {
		reason = "cache_clearing"
		failWithCode(w, 409, "语音缓存正在清理，请重试", "speech_cache_clearing")
		return
	}
	if errors.Is(writeErr, errSpeechDocumentUnavailable) {
		if r.Context().Err() == nil {
			reason = "document_unavailable"
			failWithCode(w, 409, "文档不可用", "document_unavailable")
		}
		return
	}
	if res.canceled {
		if r.Context().Err() == nil {
			if ctx.Err() != nil {
				reason = "document_unavailable"
				failWithCode(w, 409, "文档不可用", "document_unavailable")
			} else {
				reason = "interrupted"
				failWithCode(w, 409, "朗读请求已中断，请重试", "speech_interrupted")
			}
		}
		return
	}
	if res.httpStatus != 0 {
		fail(w, res.httpStatus, res.message)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", res.mediaType)
	if docID != "" {
		if cached {
			w.Header().Set("X-NeoRead-Speech-Cache", "hit")
		} else {
			w.Header().Set("X-NeoRead-Speech-Cache", "miss")
		}
	}
	reason = "success"
	if _, err := w.Write(res.audio); err != nil {
		reason = "delivery"
	} else if docID != "" {
		s.touchSpeechLastPlayed(docID, gen)
	}
}

func (s *Server) previewSpeech(w http.ResponseWriter, r *http.Request) {
	var input struct {
		speechConfig
		Key  *string `json:"key,omitempty"`
		Text string  `json:"text,omitempty"`
	}
	if !decodeWithLimit(w, r, &input, 1<<20) {
		return
	}
	input.BaseURL = strings.TrimRight(strings.TrimSpace(input.BaseURL), "/")
	input.Model = strings.TrimSpace(input.Model)
	input.Voice = strings.TrimSpace(input.Voice)
	if utf8.RuneCountInString(input.Text) > 200 {
		fail(w, 400, "试听文本过长")
		return
	}
	text := strings.TrimSpace(input.Text)
	if text == "" {
		text = "你好，这是朗读试听。"
	}
	if !input.valid() {
		fail(w, 400, "请检查朗读地址、模型和音色。仅本机地址可以使用 HTTP。")
		return
	}
	conn, err := s.loadSpeechConfig()
	if err != nil {
		fail(w, 500, "无法读取朗读设置")
		return
	}
	if conn.Revision != input.Revision {
		failWithCode(w, 409, "朗读设置已更改，请重新打开", "speech_config_conflict")
		return
	}
	saved := conn.profile(input.Provider, input.BaseURL)
	profile := speechProfile{speechConfig: input.speechConfig}
	if !profile.setKey(w, input.Key, saved.Key) || !profile.ready(w) {
		return
	}
	started := time.Now()
	rid := requestID(r.Context())
	s.diagnosticEvent(slog.LevelInfo, "speech.preview.start", "requestId", rid, "provider", profile.Provider)
	status, reason := 0, "network"
	defer func() {
		level := slog.LevelError
		if reason == "success" || reason == "canceled" {
			level = slog.LevelInfo
		}
		s.diagnosticEvent(level, "speech.preview.finish", "requestId", rid, "provider", profile.Provider, "upstreamStatus", status, "reasonCode", reason, "durationMs", time.Since(started).Milliseconds())
	}()
	res := s.synthesizeWithPriority(r.Context(), speechConnection{speechProfile: profile}, text, speechPriorityHigh)
	status = res.upstreamStatus
	reason = res.reason
	if res.canceled {
		return
	}
	if res.httpStatus != 0 {
		fail(w, res.httpStatus, res.message)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", res.mediaType)
	reason = "success"
	if _, err := w.Write(res.audio); err != nil {
		reason = "delivery"
	}
}
