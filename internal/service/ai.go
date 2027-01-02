package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/basketikun/chatgpt2api/internal/config"
	"github.com/basketikun/chatgpt2api/internal/protocol"
	"github.com/basketikun/chatgpt2api/internal/repository"
	chatgpt "github.com/basketikun/chatgpt2api/internal/upstream"
	"github.com/disintegration/imaging"
)

type AIService struct {
	accounts *AccountService
	catalog  *CatalogService
	images   *ImageService
	logs     *LogService
	proxy    *ProxyService
	config   *config.Config
	cacheMu  sync.Mutex
	cache    map[string]cachedProtocol
}
type cachedProtocol struct {
	Value     json.RawMessage
	ExpiresAt time.Time
}

type searchConversationFetchResult struct {
	Detail map[string]any
	Err    error
}

type ImageRequest struct {
	Prompt         string
	Model          string
	Count          int
	Size           string
	Quality        string
	ResponseFormat string
	BaseURL        string
	Stream         bool
	HistoryID      *int64
	TurnID         *int64
	Images         [][]byte
	ImageNames     []string
	ImageMIMEs     []string
	Masks          [][]byte
	MaskNames      []string
	MaskMIMEs      []string
}
type ImageResult struct {
	B64           string
	URL           string
	RevisedPrompt string
}
type ImageError struct {
	Err            error
	Status         int
	Type           string
	Code           string
	Param          any
	ConversationID string
	AccountEmail   string
	RetryAfter     int
}

func (e *ImageError) Error() string { return e.Err.Error() }

func NewAIService(accounts *AccountService, catalog *CatalogService, images *ImageService, logs *LogService, proxy *ProxyService, config *config.Config) *AIService {
	return &AIService{accounts: accounts, catalog: catalog, images: images, logs: logs, proxy: proxy, config: config, cache: map[string]cachedProtocol{}}
}

func (s *AIService) Text(ctx context.Context, modelName string, messages []map[string]any, effort string, search bool, delta func(string) error, callLog *CallLog) (string, error) {
	if modelName == "" {
		modelName = s.config.DefaultModel
	}
	callLog.Update(map[string]any{"model": modelName})
	backendModel := modelName
	if search {
		backendModel = s.config.DefaultModel
	}
	output := strings.Builder{}
	var err error
	accountTypes := map[string]bool(nil)
	if backendModel != "auto" {
		accountTypes, err = s.catalog.AccountTypesForModel(ctx, backendModel)
		if err != nil {
			return "", err
		}
	}
	if plans := callLog.identity.Plans; len(plans) > 0 {
		allowed := map[string]bool{}
		for _, plan := range plans {
			allowed[plan] = accountTypes == nil || accountTypes[plan]
		}
		accountTypes = allowed
	}
	attempted, conversationID, email := map[string]bool{}, "", ""
	for {
		token, tokenErr := s.accounts.TextTokenForModel(ctx, attempted, accountTypes, backendModel)
		if tokenErr != nil {
			err = tokenErr
			break
		}
		attempted[token] = true
		account, accountErr := s.accounts.EnsureMemoryDisabled(ctx, token)
		if accountErr != nil {
			err = accountErr
			break
		}
		token = account.AccessToken
		attempted[token] = true
		email = ""
		if account.Email != nil {
			email = *account.Email
		}
		callLog.Update(map[string]any{"account_email": email})
		callLog.Add("已选择上游账号", map[string]any{"account_email": email})
		client := chatgpt.NewOpenAIBackendAPI(token, account.Proxy, s.proxy, s.config).WithAccountID(account.AccountID)
		searchPrefetchCtx, cancelSearchPrefetch := context.WithCancel(ctx)
		searchPrefetchStarted := false
		var searchPrefetchCh chan searchConversationFetchResult
		startSearchPrefetch := func(id string) {
			if searchPrefetchStarted || id == "" {
				return
			}
			searchPrefetchStarted = true
			searchPrefetchCh = make(chan searchConversationFetchResult, 1)
			go func() {
				detail, fetchErr := client.SearchConversation(searchPrefetchCtx, id)
				searchPrefetchCh <- searchConversationFetchResult{Detail: detail, Err: fetchErr}
			}()
		}
		emitted := false
		callLog.Add("开始准备上游请求", map[string]any{"model": backendModel, "thinking_effort": effort, "search": search})
		var rawBuilder strings.Builder
		rawTail := ""
		hasCitationMarker := false
		citationMode := false
		searchTail := ""
		var searchSources []protocol.SearchSource
		var searchDetail map[string]any
		sourcesByReference := map[string]protocol.SearchSource{}
		pendingStreamCitation := ""
		sanitizer := protocol.NewGenUISanitizer()
		genUIDeduper := newGenUIStreamDeduper()
		genUIDeduper.Enable(output.String())
		eventCallback := func(event map[string]any) {
			if !protocol.HasSearchSourcePayload(event) {
				return
			}
			for _, source := range protocol.ExtractSearchSources(event) {
				if source.Reference == "" || source.URL == "" {
					continue
				}
				current, exists := sourcesByReference[strings.ToLower(source.Reference)]
				if !exists || current.URL == "" || current.Title == "" {
					sourcesByReference[strings.ToLower(source.Reference)] = source
				}
			}
		}
		currentSources := func() []protocol.SearchSource {
			result := make([]protocol.SearchSource, 0, len(sourcesByReference))
			for _, source := range sourcesByReference {
				result = append(result, source)
			}
			return result
		}
		createdCallback := func(id string) error {
			conversationID = id
			return nil
		}
		conversationID, err = client.StartConversationWithEventCallback(ctx, messages, backendModel, effort, nil, search, func(value string) error {
			rawBuilder.WriteString(value)
			rawTail += value
			if len(rawTail) > 512 {
				rawTail = rawTail[len(rawTail)-512:]
			}
			hasCitationMarker = hasCitationMarker || protocol.HasSearchCitationMarker(rawTail)
			if hasCitationMarker && protocol.HasSearchCitationReference(rawTail) {
				startSearchPrefetch(conversationID)
			}
			if search || citationMode || hasCitationMarker {
				citationMode = true
				value = protocol.PreserveSearchCitationMarkers(value)
				if delta != nil {
					if pendingStreamCitation != "" {
						pendingStreamCitation += value
						sources := currentSources()
						if len(sources) > 0 {
							value = protocol.ResolveSearchCitationLinks(pendingStreamCitation, sources)
						} else {
							value = pendingStreamCitation + value
						}
						pendingStreamCitation = ""
					} else if prefix, reference, suffix, ok := protocol.SplitSearchCitationReference(value); ok {
						pendingStreamCitation = reference + suffix
						value = prefix
						sources := currentSources()
						if len(sources) > 0 {
							value += protocol.ResolveSearchCitationLinks(pendingStreamCitation, sources)
							pendingStreamCitation = ""
						} else {
							value += pendingStreamCitation
							pendingStreamCitation = ""
						}
					}
				} else if searchTail != "" {
					searchTail += value
					value = ""
				} else {
					var tail string
					value, tail = protocol.SplitSearchCitationTail(value)
					searchTail = tail
				}
				if value == "" {
					return nil
				}
			} else {
				value = protocol.PreserveSearchCitationMarkers(value)
			}
			cleaned := sanitizer.Feed(value)
			cleaned = dedupeVisibleDelta(output.String(), cleaned)
			if !genUIDeduper.inFence && !strings.Contains(cleaned, "```") {
				cleaned = dedupeInternalRepeatedOverlap(cleaned)
				cleaned = dedupeAdjacentParagraphs(cleaned)
			}
			cleaned = genUIDeduper.Feed(cleaned)
			if cleaned != "" {
				emitted = true
				output.WriteString(cleaned)
				if delta != nil {
					return delta(cleaned)
				}
			}
			return nil
		}, createdCallback, eventCallback)
		raw := rawBuilder.String()
		if err != nil {
			cancelSearchPrefetch()
			if searchPrefetchStarted {
				<-searchPrefetchCh
			}
		}
		if err == nil {
			if conversationID != "" && (search || protocol.HasSearchCitationMarker(raw)) {
				if searchPrefetchStarted {
					prefetched := <-searchPrefetchCh
					searchDetail, err = prefetched.Detail, prefetched.Err
					if err == nil {
						searchSources = protocol.ExtractSearchSources(searchDetail)
					}
					if err != nil || !protocol.SearchSourcesCoverReferences(raw, searchSources) {
						finalDetail, finalErr := client.SearchConversation(ctx, conversationID)
						if finalErr == nil {
							searchDetail, searchSources, err = finalDetail, protocol.ExtractSearchSources(finalDetail), nil
						} else if err == nil {
							err = finalErr
						}
					}
				} else {
					searchDetail, err = client.SearchConversation(ctx, conversationID)
					if err == nil {
						searchSources = protocol.ExtractSearchSources(searchDetail)
					}
				}
				if err != nil {
					callLog.Add("搜索来源提取失败", map[string]any{"error": err.Error()})
					err = nil
				}
			}
			if pendingStreamCitation != "" {
				if len(searchSources) > 0 {
					pendingStreamCitation = protocol.ResolveSearchCitationLinks(pendingStreamCitation, searchSources)
				}
				cleaned := sanitizer.Feed(pendingStreamCitation)
				pendingStreamCitation = ""
				if cleaned != "" {
					output.WriteString(cleaned)
					if delta != nil {
						if err := delta(cleaned); err != nil {
							return output.String(), err
						}
					}
				}
			}
			if searchTail != "" {
				resolvedTail := protocol.ResolveSearchCitationLinks(searchTail, searchSources)
				cleaned := sanitizer.Feed(resolvedTail)
				cleaned = dedupeVisibleDelta(output.String(), cleaned)
				if !genUIDeduper.inFence && !strings.Contains(cleaned, "```") {
					cleaned = dedupeInternalRepeatedOverlap(cleaned)
					cleaned = dedupeAdjacentParagraphs(cleaned)
				}
				cleaned = genUIDeduper.Feed(cleaned)
				if cleaned != "" {
					emitted = true
					output.WriteString(cleaned)
					if delta != nil {
						if err := delta(cleaned); err != nil {
							return output.String(), err
						}
					}
				}
			}
			if tail := sanitizer.Flush(); tail != "" {
				tail = dedupeVisibleDelta(output.String(), tail)
				if !genUIDeduper.inFence && !strings.Contains(tail, "```") {
					tail = dedupeInternalRepeatedOverlap(tail)
					tail = dedupeAdjacentParagraphs(tail)
				}
				tail = genUIDeduper.Feed(tail)
				output.WriteString(tail)
				if delta != nil {
					if err := delta(tail); err != nil {
						return output.String(), err
					}
				}
			}
			if tail := genUIDeduper.Flush(); tail != "" {
				output.WriteString(tail)
				if delta != nil {
					if err := delta(tail); err != nil {
						return output.String(), err
					}
				}
			}
			if searchDetail != nil {
				sources := searchSources
				// Non-streaming callers can receive the completed body after source
				// metadata is available, so resolve reference-style citations into
				// ordinary inline links before returning it.
				if delta == nil {
					resolved := protocol.ResolveSearchCitationLinks(output.String(), sources)
					if resolved != output.String() {
						output.Reset()
						output.WriteString(resolved)
					}
				}
				// Citation markers have already been resolved in the held tail.
				// Only append a fallback list for sources that are still absent
				// from the body, avoiding a duplicate list at the end.
				sourceLinks := protocol.SearchSourceLinks(sources, output.String(), raw)
				if sourceLinks != "" {
					output.WriteString(sourceLinks)
					callLog.Add("已提取搜索来源", map[string]any{"source_count": strings.Count(sourceLinks, "- [")})
					if delta != nil {
						if err := delta(sourceLinks); err != nil {
							return output.String(), err
						}
					}
				}
				if delta != nil {
					definitions := protocol.SearchCitationDefinitionBlock(sources, raw)
					if definitions != "" {
						output.WriteString(definitions)
						if err := delta(definitions); err != nil {
							return output.String(), err
						}
					}
				}
			}
			s.accounts.MarkTextUsed(ctx, token)
			if s.config.Account.RemoveConversation && conversationID != "" {
				client.DeleteConversation(context.Background(), conversationID)
			}
			cancelSearchPrefetch()
			break
		}
		cancelSearchPrefetch()
		s.accounts.RecordTextError(ctx, token, err)
		callLog.Add("上游调用失败", map[string]any{"error": err.Error(), "response_started": emitted})
		if emitted || !invalidTokenError(err) {
			break
		}
		refreshed, refreshErr := s.accounts.RefreshToken(ctx, token, true)
		if refreshErr == nil && refreshed != "" && refreshed != token && !attempted[refreshed] {
			continue
		}
		s.accounts.RemoveInvalid(ctx, token)
	}
	if err == nil {
		callLog.Update(map[string]any{"conversation_id": conversationID})
		callLog.Add("上游 SSE 已完成", map[string]any{"conversation_id": conversationID, "output_chars": output.Len()})
	}
	if err != nil {
		callLog.Save("调用失败", "failed", map[string]any{"error": err.Error(), "account_email": email, "conversation_id": conversationID})
	} else {
		callLog.Save("调用完成", "success", map[string]any{"account_email": email, "conversation_id": conversationID})
	}
	return output.String(), err
}

// searchStreamVisibleDelta keeps a transformed search stream append-only. The
// cumulative citation rewrite can change an earlier reference after its source
// metadata arrives; dropping the current chunk on that mismatch truncates the
// rest of the answer. Preserve the incoming chunk and continue accumulating it.
func searchStreamVisibleDelta(raw, clean, incoming string) (string, string) {
	next := protocol.PreserveSearchCitationMarkers(protocol.CleanSearchText(raw))
	if strings.HasPrefix(next, clean) {
		return next, strings.TrimPrefix(next, clean)
	}
	return next, protocol.PreserveSearchCitationMarkers(incoming)
}

// dedupeVisibleDelta protects downstream SSE clients from an upstream stream
// that mixes append patches with overlapping snapshots. ChatGPT occasionally
// repeats the tail of the previous snapshot when it switches from a patch to a
// complete message. OpenAI clients append every delta they receive, so sending
// that overlap produces text such as "...最近几周的最近几周的表现...".
//
// Only a meaningful UTF-8 overlap is removed. Short overlaps are left alone so
// ordinary prose that happens to repeat a character at a chunk boundary keeps
// its original meaning.
func dedupeVisibleDelta(already, delta string) string {
	if already == "" || delta == "" {
		return delta
	}
	max := len(already)
	if len(delta) < max {
		max = len(delta)
	}
	for overlap := max; overlap >= 12; overlap-- {
		if !utf8.ValidString(already[len(already)-overlap:]) || !utf8.ValidString(delta[:overlap]) {
			continue
		}
		if already[len(already)-overlap:] == delta[:overlap] {
			return delta[overlap:]
		}
	}
	trimmed := strings.TrimLeft(delta, "\r\n")
	if trimmed != delta {
		trimMax := len(already)
		if len(trimmed) < trimMax {
			trimMax = len(trimmed)
		}
		for overlap := trimMax; overlap >= 24; overlap-- {
			if !utf8.ValidString(already[len(already)-overlap:]) || !utf8.ValidString(trimmed[:overlap]) {
				continue
			}
			if already[len(already)-overlap:] == trimmed[:overlap] {
				return trimmed[overlap:]
			}
		}
	}
	return delta
}

func dedupeAdjacentParagraphs(text string) string {
	parts := strings.Split(text, "\n\n")
	if len(parts) < 2 {
		return text
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if len(trimmed) >= 48 && len(out) > 0 && trimmed == strings.TrimSpace(out[len(out)-1]) {
			continue
		}
		out = append(out, part)
	}
	return strings.Join(out, "\n\n")
}

func dedupeInternalRepeatedOverlap(text string) string {
	for pass := 0; pass < 32 && len(text) >= 36; pass++ {
		removed := false
		for gapStart := 0; gapStart < len(text); {
			r, size := utf8.DecodeRuneInString(text[gapStart:])
			if size <= 0 {
				break
			}
			if !strings.ContainsRune(" \t\r\n", r) {
				gapStart += size
				continue
			}
			gapEnd := gapStart + size
			for gapEnd < len(text) {
				next, nextSize := utf8.DecodeRuneInString(text[gapEnd:])
				if !strings.ContainsRune(" \t\r\n", next) {
					break
				}
				gapEnd += nextSize
			}
			left, right := text[:gapStart], text[gapEnd:]
			maxShortOverlap := len(left)
			if len(right) < maxShortOverlap {
				maxShortOverlap = len(right)
			}
			if maxShortOverlap > 512 {
				maxShortOverlap = 512
			}
			overlap := 0
			for candidate := maxShortOverlap; candidate >= 18; candidate-- {
				leftSuffix, rightPrefix := left[len(left)-candidate:], right[:candidate]
				if utf8.ValidString(leftSuffix) && utf8.ValidString(rightPrefix) && leftSuffix == rightPrefix {
					overlap = candidate
					break
				}
			}
			if strings.ContainsAny(text[gapStart:gapEnd], "\r\n") &&
				(overlap == 0 || (overlap == 512 && len(left) > 512 && len(right) > 512)) {
				if longOverlap := longestUTF8Overlap(left, right, 64*1024); longOverlap > overlap {
					overlap = longOverlap
				}
			}
			if overlap >= 18 {
				if overlap < len(right) {
					after, _ := utf8.DecodeRuneInString(right[overlap:])
					if after != '\n' && after != '\r' && after != '\t' && after != ' ' && !strings.ContainsRune("，。；：！？.!?,;:)」』】", after) {
						gapStart = gapEnd
						continue
					}
				}
				text = left + right[overlap:]
				removed = true
				break
			}
			if removed {
				break
			}
			gapStart = gapEnd
		}
		if !removed {
			break
		}
	}
	return text
}

// longestUTF8Overlap finds the longest prefix of right that is also a suffix
// of left. KMP keeps this linear for long rebuilt snapshots, which can repeat
// several thousand characters between stream chunks.
func longestUTF8Overlap(left, right string, maxBytes int) int {
	limit := len(right)
	if limit > len(left) {
		limit = len(left)
	}
	if limit > maxBytes {
		limit = maxBytes
	}
	for limit > 0 && limit < len(right) && !utf8.RuneStart(right[limit]) {
		limit--
	}
	if limit < 18 {
		return 0
	}
	pattern := right[:limit]
	failure := make([]int, limit)
	for index, matched := 1, 0; index < limit; index++ {
		for matched > 0 && pattern[index] != pattern[matched] {
			matched = failure[matched-1]
		}
		if pattern[index] == pattern[matched] {
			matched++
		}
		failure[index] = matched
	}
	matched := 0
	for index := len(left) - limit; index < len(left); index++ {
		for matched > 0 && left[index] != pattern[matched] {
			matched = failure[matched-1]
		}
		if left[index] == pattern[matched] {
			matched++
		}
		if matched == limit && index+1 < len(left) {
			matched = failure[matched-1]
		}
	}
	for matched >= 18 && (!utf8.ValidString(left[len(left)-matched:]) || !utf8.ValidString(right[:matched])) {
		matched--
	}
	return matched
}

func (s *AIService) PrepareMessages(messages []map[string]any) []map[string]any {
	if s.config.SystemPrompt != "" {
		messages = append([]map[string]any{{"role": "system", "content": s.config.SystemPrompt}}, messages...)
	}
	if !s.config.Cache.NormalizeMessages {
		return messages
	}
	result := make([]map[string]any, 0, len(messages))
	previous := ""
	for _, message := range messages {
		if s.config.Cache.DropAssistantHistory && message["role"] == "assistant" {
			continue
		}
		data, _ := json.Marshal(message)
		signature := string(data)
		if s.config.Cache.DropAdjacentDuplicates && signature == previous {
			continue
		}
		result = append(result, message)
		previous = signature
	}
	return result
}

// ProtocolCacheKey 按接口协议分区缓存：/v1/chat/completions 与 /v1/responses
// 归一化后的 messages 可能完全相同，key 里必须带协议，否则会互相命中对方的响应格式。
func (s *AIService) ProtocolCacheKey(protocol string, body map[string]any, messages []map[string]any, stream bool) string {
	keys := []string{"frequency_penalty", "max_completion_tokens", "max_tokens", "metadata", "model", "presence_penalty", "reasoning_effort", "response_format", "seed", "stop", "stream_options", "temperature", "thinking_effort", "tool_choice", "tools", "top_p", "user", "reasoning"}
	payload := map[string]any{"protocol": protocol, "messages": messages, "stream": stream}
	for _, key := range keys {
		if value, ok := body[key]; ok {
			payload[key] = value
		}
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (s *AIService) CachedProtocol(key string, stream bool, target any) bool {
	if !s.config.Cache.Enabled || s.config.Cache.TTLSeconds <= 0 || stream && !s.config.Cache.StreamCache {
		return false
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	item, ok := s.cache[key]
	if !ok || time.Now().After(item.ExpiresAt) {
		delete(s.cache, key)
		return false
	}
	return json.Unmarshal(item.Value, target) == nil
}

func (s *AIService) StoreProtocol(key string, stream bool, value any) {
	if !s.config.Cache.Enabled || s.config.Cache.TTLSeconds <= 0 || stream && !s.config.Cache.StreamCache {
		return
	}
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	now := time.Now()
	for current, item := range s.cache {
		if now.After(item.ExpiresAt) {
			delete(s.cache, current)
		}
	}
	for len(s.cache) >= max(1, s.config.Cache.MaxEntries) {
		oldest := ""
		for current, item := range s.cache {
			if oldest == "" || item.ExpiresAt.Before(s.cache[oldest].ExpiresAt) {
				oldest = current
			}
		}
		delete(s.cache, oldest)
	}
	s.cache[key] = cachedProtocol{Value: data, ExpiresAt: now.Add(time.Duration(s.config.Cache.TTLSeconds) * time.Second)}
}

// generateImage 选一个账号生成一张图；accountSwitched 表示因账号限流/上传429/401需切换其他账号，retryable 表示换号重试可能成功。
func (s *AIService) generateImage(ctx context.Context, request ImageRequest, callLog *CallLog, index int, excludedIDs []int64) (ImageResult, int64, bool, bool, error) {
	needUpload := len(request.Images) > 0
	lease, err := s.accounts.AcquireImageLease(ctx, callLog.identity.Routes, callLog.identity.Plans, needUpload, excludedIDs)
	if err != nil {
		imageErr := newImageError(err)
		if imageErr.Code == "no_authorized_image_account" {
			callLog.Add("无符合该密钥授权套餐/线路的可用账号", map[string]any{
				"position": index,
				"plans":    callLog.identity.Plans,
				"routes":   callLog.identity.Routes,
				"error":    imageErr.Error(),
			})
		}
		return ImageResult{}, 0, false, false, imageErr
	}
	outcome := repository.ImageOutcome{Kind: repository.ImageOutcomeFail}
	defer func() {
		outcome.Now = time.Now().UTC()
		s.accounts.FinishImageLease(context.Background(), lease, outcome)
	}()

	codex := lease.IsCodex && slices.Contains(callLog.identity.Routes, "codex")
	email := lease.Email
	activeToken := lease.AccessToken
	callLog.Update(map[string]any{"account_email": email})
	callLog.Add("已选择上游账号", map[string]any{"account_email": email, "position": index})

	var data []byte
	conversationID := ""

	if codex {
		encoded := make([]string, 0, len(request.Images))
		for _, image := range request.Images {
			encoded = append(encoded, base64.StdEncoding.EncodeToString(image))
		}
		callLog.Add("请求 Codex 图片生成", map[string]any{"position": index})
		data, err = chatgpt.NewCodexAPI(activeToken, chatgpt.CodexBaseURL, lease.Proxy, s.proxy).WithAccountID(lease.AccountIDHeader).StartImageGen(ctx, request.Prompt, s.config.Image.CodexModel, s.config.Image.CodexImageModel, encoded, defaultString(request.Size, "2048x2048"), defaultString(request.Quality, "auto"))
		if err != nil && invalidTokenError(err) {
			refreshed, authFailed, refreshErr := s.accounts.RefreshTokenAfter401(ctx, lease)
			if refreshErr == nil && refreshed != "" && refreshed != activeToken {
				activeToken = refreshed
				data, err = chatgpt.NewCodexAPI(activeToken, chatgpt.CodexBaseURL, lease.Proxy, s.proxy).WithAccountID(lease.AccountIDHeader).StartImageGen(ctx, request.Prompt, s.config.Image.CodexModel, s.config.Image.CodexImageModel, encoded, defaultString(request.Size, "2048x2048"), defaultString(request.Quality, "auto"))
			} else if authFailed {
				s.accounts.MarkInvalidIfTokenMatches(ctx, lease.AccountID, activeToken, err.Error())
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				return ImageResult{}, lease.AccountID, true, true, imageErr
			} else {
				// 刷新遇瞬时网络/代理错误或未确认令牌失效，绝不标异常或删号，保留可换号重试。
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				return ImageResult{}, lease.AccountID, false, true, imageErr
			}
		}
		if err != nil {
			if invalidTokenError(err) {
				s.accounts.MarkInvalidIfTokenMatches(ctx, lease.AccountID, activeToken, err.Error())
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				return ImageResult{}, lease.AccountID, true, true, imageErr
			}
			if decision := ClassifyUpstreamLimitError(err, time.Now().UTC()); decision.Matched {
				if decision.OutcomeKind != 0 {
					outcome = repository.ImageOutcome{
						Kind:            decision.OutcomeKind,
						CooldownUntil:   decision.CooldownUntil,
						DefaultBackoffs: decision.DefaultBackoffs,
						Reason:          decision.Reason,
					}
				}
				imageErr := &ImageError{
					Err:          err,
					Status:       decision.HTTPStatus,
					Type:         decision.ErrorType,
					Code:         decision.ErrorCode,
					AccountEmail: email,
					RetryAfter:   decision.RetryAfterSecs,
				}
				return ImageResult{}, lease.AccountID, decision.OutcomeKind != 0, decision.Retryable, imageErr
			}
			imageErr := newImageError(err)
			imageErr.AccountEmail = email
			// Codex 仅对明确的 HTTP 建连前/非2xx 错误换号重试，避免流中途断开导致重复生图。
			var httpErr *chatgpt.UpstreamHTTPError
			codexRetryable := errors.As(err, &httpErr) && imageRetryable(imageErr)
			return ImageResult{}, lease.AccountID, false, codexRetryable, imageErr
		}
		callLog.Add("Codex 图片生成完成", map[string]any{"position": index})
	} else {
		buildMessage := func() map[string]any {
			content := []any{map[string]any{"type": "text", "text": imagePrompt(request.Prompt, request.Size, request.Quality)}}
			for imageIndex, image := range request.Images {
				content = append(content, map[string]any{"type": "image", "data": image, "name": imageValue(request.ImageNames, imageIndex, "image.png"), "mime": imageValue(request.ImageMIMEs, imageIndex, "image/png")})
			}
			msg := map[string]any{"role": "user", "content": content}
			if settings := imageGenerationSettings(request.Size); settings != nil {
				msg["image_generation_settings"] = settings
			}
			return msg
		}
		privacyAccount, privacyErr := s.accounts.EnsureMemoryDisabled(ctx, activeToken)
		if privacyErr != nil {
			imageErr := newImageError(privacyErr)
			imageErr.AccountEmail = email
			return ImageResult{}, lease.AccountID, false, false, imageErr
		}
		activeToken = privacyAccount.AccessToken
		client := chatgpt.NewOpenAIBackendAPI(activeToken, lease.Proxy, s.proxy, s.config).WithAccountID(lease.AccountIDHeader)
		callLog.Add("请求上游对话", map[string]any{"position": index, "model": s.config.DefaultModel})
		policyText := strings.Builder{}
		conversationID, err = client.StartConversation(ctx, []map[string]any{buildMessage()}, s.config.DefaultModel, "", []string{"picture_v2"}, false, func(value string) error {
			policyText.WriteString(value)
			return nil
		})
		if err != nil && conversationID == "" && invalidTokenError(err) {
			refreshed, authFailed, refreshErr := s.accounts.RefreshTokenAfter401(ctx, lease)
			if refreshErr == nil && refreshed != "" && refreshed != activeToken {
				activeToken = refreshed
				client = chatgpt.NewOpenAIBackendAPI(activeToken, lease.Proxy, s.proxy, s.config).WithAccountID(lease.AccountIDHeader)
				policyText.Reset()
				conversationID, err = client.StartConversation(ctx, []map[string]any{buildMessage()}, s.config.DefaultModel, "", []string{"picture_v2"}, false, func(value string) error {
					policyText.WriteString(value)
					return nil
				})
			} else if authFailed {
				s.accounts.MarkInvalidIfTokenMatches(ctx, lease.AccountID, activeToken, err.Error())
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				return ImageResult{}, lease.AccountID, true, true, imageErr
			} else {
				// 刷新遇瞬时网络/代理错误或未确认令牌失效，绝不标异常或删号，保留可换号重试。
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				return ImageResult{}, lease.AccountID, false, conversationID == "", imageErr
			}
		}
		if err != nil {
			if invalidTokenError(err) {
				s.accounts.MarkInvalidIfTokenMatches(ctx, lease.AccountID, activeToken, err.Error())
				imageErr := newImageError(err)
				imageErr.AccountEmail = email
				return ImageResult{}, lease.AccountID, true, conversationID == "", imageErr
			}
			if decision := ClassifyUpstreamLimitError(err, time.Now().UTC()); decision.Matched {
				if decision.OutcomeKind != 0 {
					outcome = repository.ImageOutcome{
						Kind:            decision.OutcomeKind,
						CooldownUntil:   decision.CooldownUntil,
						DefaultBackoffs: decision.DefaultBackoffs,
						Reason:          decision.Reason,
					}
				}
				imageErr := &ImageError{
					Err:          err,
					Status:       decision.HTTPStatus,
					Type:         decision.ErrorType,
					Code:         decision.ErrorCode,
					AccountEmail: email,
					RetryAfter:   decision.RetryAfterSecs,
				}
				return ImageResult{}, lease.AccountID, decision.OutcomeKind != 0, decision.Retryable, imageErr
			}
			imageErr := newImageError(err)
			imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
			return ImageResult{}, lease.AccountID, false, conversationID == "" && imageRetryable(imageErr), imageErr
		}

		var ids []string
		if policyText.Len() > 0 {
			textDecision := ClassifyAssistantNoImageText(policyText.String(), time.Now().UTC())
			if textDecision.Kind != AssistantTextUnknown {
				// 明确识别到拒图/限流/故障文案后，先核实一次会话中确实没有图片，再做精准分类与冷却
				ids, err = client.ImageIDs(ctx, conversationID)
				if err == nil && len(ids) == 0 {
					switch textDecision.Kind {
					case AssistantTextContentPolicy:
						imageErr := &ImageError{Err: errors.New(policyText.String()), Status: http.StatusBadRequest, Type: "invalid_request_error", Code: "content_policy_violation", AccountEmail: email}
						return ImageResult{}, lease.AccountID, false, false, imageErr
					case AssistantTextImageQuota:
						outcome = repository.ImageOutcome{
							Kind:            repository.ImageOutcomeImageCooldown,
							CooldownUntil:   textDecision.CooldownUntil,
							DefaultBackoffs: textDecision.DefaultBackoffs,
							Reason:          textDecision.Reason,
						}
						imageErr := &ImageError{Err: errors.New(policyText.String()), Status: http.StatusTooManyRequests, Type: "insufficient_quota", Code: "insufficient_quota", AccountEmail: email, RetryAfter: textDecision.RetryAfterSecs}
						return ImageResult{}, lease.AccountID, true, true, imageErr
					case AssistantTextImageRateLimit:
						outcome = repository.ImageOutcome{
							Kind:            repository.ImageOutcomeImageCooldown,
							CooldownUntil:   textDecision.CooldownUntil,
							DefaultBackoffs: textDecision.DefaultBackoffs,
							Reason:          textDecision.Reason,
						}
						imageErr := &ImageError{Err: errors.New(policyText.String()), Status: http.StatusTooManyRequests, Type: "rate_limit_error", Code: "rate_limit_exceeded", AccountEmail: email, RetryAfter: textDecision.RetryAfterSecs}
						return ImageResult{}, lease.AccountID, true, true, imageErr
					case AssistantTextTechnicalError:
						imageErr := &ImageError{Err: errors.New(policyText.String()), Status: http.StatusBadGateway, Type: "server_error", Code: "upstream_error", AccountEmail: email}
						return ImageResult{}, lease.AccountID, false, true, imageErr
					}
				}
			}
		}

		if err == nil {
			callLog.Update(map[string]any{"conversation_id": conversationID})
			callLog.Add("上游对话已结束", map[string]any{"conversation_id": conversationID, "position": index})
			if len(ids) == 0 {
				callLog.Add("开始轮询上游图片", map[string]any{"conversation_id": conversationID, "position": index})
				ids, err = client.PollImages(ctx, conversationID)
			}
			if err == nil {
				callLog.Add("获取到上游图片", map[string]any{"conversation_id": conversationID, "image_ids": ids, "position": index})
				data, err = client.Download(ctx, conversationID, ids[0])
			} else if policyText.Len() > 0 {
				// 未知助手文案经过完整轮询后仍无图片，返回原文本但不盲目重复生图
				imageErr := &ImageError{Err: errors.New(policyText.String()), Status: http.StatusBadGateway, Type: "server_error", Code: "upstream_error", ConversationID: conversationID, AccountEmail: email}
				return ImageResult{}, lease.AccountID, false, false, imageErr
			}
		}
	}

	if err != nil {
		imageErr := newImageError(err)
		imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
		return ImageResult{}, lease.AccountID, false, conversationID == "" && imageRetryable(imageErr), imageErr
	}
	stored, err := s.images.Save(ctx, data, request.BaseURL, request.Prompt)
	if err != nil {
		imageErr := newImageError(err)
		imageErr.ConversationID, imageErr.AccountEmail = conversationID, email
		return ImageResult{}, lease.AccountID, false, false, imageErr
	}
	result := ImageResult{B64: base64.StdEncoding.EncodeToString(data), URL: stored.URL, RevisedPrompt: request.Prompt}
	callLog.Add("图片已保存", map[string]any{"position": index, "url": stored.URL})
	outcome = repository.ImageOutcome{Kind: repository.ImageOutcomeSuccess}
	return result, lease.AccountID, false, false, nil
}

func (s *AIService) Images(ctx context.Context, request ImageRequest, callLog *CallLog) ([]ImageResult, error) {
	if request.Model == "" || request.Model == "auto" {
		request.Model = s.config.ImageModelName
	}
	if !s.IsImageModel(request.Model) {
		err := newImageError(fmt.Errorf("unsupported image model, supported models: %s", s.config.ImageModelName))
		callLog.Save("调用失败", "failed", map[string]any{"error": err.Error()})
		return nil, err
	}
	if request.Count < 1 || request.Count > 4 {
		err := errors.New("n must be between 1 and 4")
		callLog.Save("调用失败", "failed", map[string]any{"error": err.Error()})
		return nil, err
	}
	if s.config.BaseURL != "" {
		request.BaseURL = s.config.BaseURL
	}
	request.Images = applyMasks(request.Images, request.Masks)
	results := make([]ImageResult, request.Count)
	errs := make(chan error, request.Count)
	var wait sync.WaitGroup
	for index := range request.Count {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			excludedIDs := []int64{}
			excludedSet := map[int64]bool{}
			accountSwitches := 0
			transientAttempts := 0
			maxAccountSwitches := max(10, s.config.Image.AccountRetries+1)
			var lastLimitErr *ImageError
			for {
				result, accountID, accountSwitched, retryable, err := s.generateImage(ctx, request, callLog, index, excludedIDs)
				if err == nil {
					results[index] = result
					return
				}
				if accountID > 0 && !excludedSet[accountID] {
					excludedSet[accountID] = true
					excludedIDs = append(excludedIDs, accountID)
				}
				var ie *ImageError
				if errors.As(err, &ie) && ie.Status == http.StatusTooManyRequests {
					lastLimitErr = ie
				}
				if !retryable || ctx.Err() != nil {
					if ie != nil && ie.Code == "insufficient_quota" && ie.RetryAfter == 0 && lastLimitErr != nil && lastLimitErr.RetryAfter > 0 {
						ie.RetryAfter = lastLimitErr.RetryAfter
					}
					errs <- err
					return
				}
				if accountSwitched {
					accountSwitches++
					if accountSwitches >= maxAccountSwitches {
						errs <- err
						return
					}
					callLog.Add("账号限流切换其他账号重试", map[string]any{"position": index, "switch": accountSwitches, "error": err.Error()})
					continue
				}
				if transientAttempts >= s.config.Image.AccountRetries {
					errs <- err
					return
				}
				transientAttempts++
				callLog.Add("更换账号重试", map[string]any{"position": index, "attempt": transientAttempts, "error": err.Error()})
			}
		}(index)
	}
	wait.Wait()
	close(errs)
	if err := <-errs; err != nil {
		detail := map[string]any{"error": err.Error()}
		var imageErr *ImageError
		if errors.As(err, &imageErr) {
			detail["account_email"], detail["conversation_id"] = imageErr.AccountEmail, imageErr.ConversationID
		}
		callLog.Save("调用失败", "failed", detail)
		return nil, err
	}
	urls := make([]string, 0, len(results))
	for _, result := range results {
		urls = append(urls, result.URL)
	}
	callLog.Save("调用完成", "success", map[string]any{"urls": urls})
	return results, nil
}

func (s *AIService) IsImageModel(model string) bool { return model == s.config.ImageModelName }

func newImageError(err error) *ImageError {
	var imageErr *ImageError
	if errors.As(err, &imageErr) {
		return imageErr
	}
	// 上游 prepare 接口对会话准备参数返回 400/422 时与账号无关，换号重试没有意义。
	var upstreamErr *chatgpt.UpstreamHTTPError
	if errors.As(err, &upstreamErr) && upstreamErr.Context == "/backend-api/f/conversation/prepare" && (upstreamErr.StatusCode == http.StatusBadRequest || upstreamErr.StatusCode == http.StatusUnprocessableEntity) {
		return &ImageError{Err: err, Status: http.StatusUnprocessableEntity, Type: "invalid_request_error", Code: "upstream_prepare_rejected"}
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "图片额度") || strings.Contains(message, "no available") && strings.Contains(message, "image quota") {
		return &ImageError{Err: errors.New("no available image quota"), Status: 429, Type: "insufficient_quota", Code: "insufficient_quota"}
	}
	if strings.Contains(message, "content policy") || strings.Contains(message, "content_policy") || strings.Contains(message, "safety policy") {
		return &ImageError{Err: err, Status: 400, Type: "invalid_request_error", Code: "content_policy_violation"}
	}
	return &ImageError{Err: err, Status: 502, Type: "server_error", Code: "upstream_error"}
}

// imageRetryable 判断换账号重试是否有意义：内容违规和上游准备参数被拒绝都与账号无关。
func imageRetryable(err *ImageError) bool {
	return err.Code != "content_policy_violation" && err.Code != "upstream_prepare_rejected"
}

func imageValue(values []string, index int, fallback string) string {
	if index < len(values) && values[index] != "" {
		return values[index]
	}
	return fallback
}

func applyMasks(images [][]byte, masks [][]byte) [][]byte {
	if len(masks) == 0 {
		return images
	}
	result := make([][]byte, 0, len(images))
	for index, data := range images {
		source, err := imaging.Decode(bytes.NewReader(data))
		if err != nil {
			result = append(result, data)
			continue
		}
		maskData := masks[min(index, len(masks)-1)]
		mask, err := imaging.Decode(bytes.NewReader(maskData))
		if err != nil {
			result = append(result, data)
			continue
		}
		bounds := source.Bounds()
		resized := imaging.Resize(mask, bounds.Dx(), bounds.Dy(), imaging.Lanczos)
		alpha := image.NewAlpha(bounds)
		for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
			for x := bounds.Min.X; x < bounds.Max.X; x++ {
				alpha.SetAlpha(x, y, color.Alpha{A: color.GrayModel.Convert(resized.At(x, y)).(color.Gray).Y})
			}
		}
		output := image.NewNRGBA(bounds)
		draw.DrawMask(output, bounds, source, bounds.Min, alpha, bounds.Min, draw.Src)
		buffer := bytes.NewBuffer(nil)
		if png.Encode(buffer, output) == nil {
			result = append(result, buffer.Bytes())
		} else {
			result = append(result, data)
		}
	}
	return result
}

// imagePrompt 现在只把质量提示写进正文；尺寸改由 message.metadata.image_generation_settings
// 的 aspect_ratio 表达，避免把 "2048x2048" 这类客户端参数直接塞给模型。
func imagePrompt(prompt string, size string, quality string) string {
	hints := []string{}
	if quality != "" && quality != "auto" {
		hints = append(hints, "输出图片质量为 "+quality+"。")
	}
	if len(hints) == 0 {
		return prompt
	}
	return prompt + "\n\n" + strings.Join(hints, "")
}

// imageGenerationSettings 把尺寸换算成网页端支持的宽高比枚举。
func imageGenerationSettings(size string) map[string]any {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(size)), "x")
	if len(parts) != 2 {
		return nil
	}
	width, widthErr := strconv.Atoi(strings.TrimSpace(parts[0]))
	height, heightErr := strconv.Atoi(strings.TrimSpace(parts[1]))
	if widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
		return nil
	}
	ratio := float64(width) / float64(height)
	options := []struct {
		label string
		value float64
	}{{"1:1", 1}, {"4:3", 4.0 / 3}, {"3:4", 3.0 / 4}, {"16:9", 16.0 / 9}, {"9:16", 9.0 / 16}}
	best, bestDiff := "", math.MaxFloat64
	for _, option := range options {
		diff := math.Abs(math.Log(ratio / option.value))
		if diff < bestDiff {
			best, bestDiff = option.label, diff
		}
	}
	return map[string]any{"aspect_ratio": best, "image_count": 1}
}
func defaultString(value string, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
func NewID(prefix string) string {
	return prefix + strings.ReplaceAll(fmt.Sprint(time.Now().UnixNano()), "-", "")
}
