package service

import (
	"fmt"
	"hash/fnv"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/cachex"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/hot"
)

const (
	ginKeyChannelAffinityCacheKey    = "channel_affinity_cache_key"
	ginKeyChannelAffinityTTLSeconds  = "channel_affinity_ttl_seconds"
	ginKeyChannelAffinityMeta        = "channel_affinity_meta"
	ginKeyChannelAffinityLogInfo     = "channel_affinity_log_info"
	ginKeyChannelAffinitySkipRetry   = "channel_affinity_skip_retry_on_failure"
	ginKeyChannelAffinitySelection   = "channel_affinity_selection"
	ginKeyChannelAffinityState       = "channel_affinity_state"
	ginKeyChannelAffinityProbeID     = "channel_affinity_probe_channel_id"
	ginKeyChannelAffinityFirstFRT    = "channel_affinity_first_frt"
	ginKeyChannelAffinityRetryOffset = "channel_affinity_retry_offset"

	channelAffinityUsageCacheStatsNamespace = "new-api:channel_affinity_usage_cache_stats:v1"
)

const (
	channelAffinityFRTSlowCountThreshold      = 2
	channelAffinityFRTColdStartBaselineMs     = 15_000.0
	channelAffinityFRTReferenceMinMs          = 8_000.0
	channelAffinityFRTReferenceMaxMs          = 15_000.0
	channelAffinityFRTExplosionMs             = 15_000.0
	channelAffinityFRTMinimumDispersionMs     = 500.0
	channelAffinityFRTMADMultiplier           = 1.4826
	channelAffinityFRTDynamicDispersionFactor = 1.5
	channelAffinityFRTRecentSampleLimit       = 16
	channelAffinityFRTMinimumSamples          = 3
	channelAffinityFRTStateTTL                = 30 * time.Minute
	channelAffinityFRTSampleTTL               = 5 * time.Minute
	channelAffinityFRTPeakDecay               = 3 * time.Minute
	channelAffinityFRTStableCountThreshold    = 3
	channelAffinityFRTProbeCooldown           = 5 * time.Minute
	channelAffinityFRTMinimumAdvantageMs      = 1_000.0
	channelAffinityFRTSamePriorityAdvantage   = 0.20
	channelAffinityFRTCrossPriorityAdvantage  = 0.40
)

var (
	channelAffinityUsageCacheStatsOnce  sync.Once
	channelAffinityUsageCacheStatsCache *cachex.HybridCache[ChannelAffinityUsageCacheCounters]

	channelAffinityRegexCache sync.Map // map[string]*regexp.Regexp
)

type channelAffinityMeta struct {
	CacheKey       string
	TTLSeconds     int
	RuleName       string
	SkipRetry      bool
	ParamTemplate  map[string]any
	KeySourceType  string
	KeySourceKey   string
	KeySourcePath  string
	KeyHint        string
	KeyFingerprint string
	UsingGroup     string
	ModelName      string
	RequestPath    string
}

type channelAffinitySelection struct {
	Group       string
	Priority    int64
	AffinityHit bool
}

type ChannelAffinityStatsContext struct {
	RuleName       string
	UsingGroup     string
	KeyFingerprint string
	TTLSeconds     int64
}

const (
	cacheTokenRateModeCachedOverPrompt           = "cached_over_prompt"
	cacheTokenRateModeCachedOverPromptPlusCached = "cached_over_prompt_plus_cached"
	cacheTokenRateModeMixed                      = "mixed"
)

type ChannelAffinityCacheStats struct {
	Enabled       bool           `json:"enabled"`
	Total         int            `json:"total"`
	Unknown       int            `json:"unknown"`
	ByRuleName    map[string]int `json:"by_rule_name"`
	CacheCapacity int            `json:"cache_capacity"`
	CacheAlgo     string         `json:"cache_algo"`
}

func GetChannelAffinityCacheStats() ChannelAffinityCacheStats {
	setting := operation_setting.GetChannelAffinitySetting()
	if setting == nil {
		return ChannelAffinityCacheStats{
			Enabled:    false,
			Total:      0,
			Unknown:    0,
			ByRuleName: map[string]int{},
		}
	}

	cache := getChannelAffinityCache()
	mainCap, _ := cache.Capacity()
	mainAlgo, _ := cache.Algorithm()

	rules := setting.Rules
	ruleByName := make(map[string]operation_setting.ChannelAffinityRule, len(rules))
	for _, r := range rules {
		name := strings.TrimSpace(r.Name)
		if name == "" {
			continue
		}
		if !r.IncludeRuleName {
			continue
		}
		ruleByName[name] = r
	}

	byRuleName := make(map[string]int, len(ruleByName))
	for name := range ruleByName {
		byRuleName[name] = 0
	}

	keys, err := cache.Keys()
	if err != nil {
		common.SysError(common.LogText("channel affinity cache list keys failed: err=%v", err))
		keys = nil
	}
	total := len(keys)
	unknown := 0
	for _, k := range keys {
		prefix := channelAffinityCacheNamespace + ":"
		if !strings.HasPrefix(k, prefix) {
			unknown++
			continue
		}
		rest := strings.TrimPrefix(k, prefix)
		parts := strings.Split(rest, ":")
		if len(parts) < 2 {
			unknown++
			continue
		}
		ruleName := parts[0]
		rule, ok := ruleByName[ruleName]
		if !ok {
			unknown++
			continue
		}
		if rule.IncludeModelName {
			if len(parts) < 3 {
				unknown++
				continue
			}
		}
		if rule.IncludeUsingGroup {
			minParts := 3
			if rule.IncludeModelName {
				minParts = 4
			}
			if len(parts) < minParts {
				unknown++
				continue
			}
		}
		byRuleName[ruleName]++
	}

	return ChannelAffinityCacheStats{
		Enabled:       setting.Enabled,
		Total:         total,
		Unknown:       unknown,
		ByRuleName:    byRuleName,
		CacheCapacity: mainCap,
		CacheAlgo:     mainAlgo,
	}
}

func ClearChannelAffinityCacheAll() int {
	cache := getChannelAffinityCache()
	keys, err := cache.Keys()
	if err != nil {
		common.SysError(common.LogText("channel affinity cache list keys failed: err=%v", err))
		keys = nil
	}
	if len(keys) > 0 {
		if _, err := cache.DeleteMany(keys); err != nil {
			common.SysError(common.LogText("channel affinity cache delete many failed: err=%v", err))
		}
	}
	return len(keys)
}

func ClearChannelAffinityCacheByRuleName(ruleName string) (int, error) {
	ruleName = strings.TrimSpace(ruleName)
	if ruleName == "" {
		return 0, common.NewMessage("rule_name cannot be empty")
	}

	setting := operation_setting.GetChannelAffinitySetting()
	if setting == nil {
		return 0, common.NewMessage("Channel affinity settings are not initialized")
	}

	var matchedRule *operation_setting.ChannelAffinityRule
	for i := range setting.Rules {
		r := &setting.Rules[i]
		if strings.TrimSpace(r.Name) != ruleName {
			continue
		}
		matchedRule = r
		break
	}
	if matchedRule == nil {
		return 0, common.NewMessage("Unknown rule name")
	}
	if !matchedRule.IncludeRuleName {
		return 0, common.NewMessage("This rule does not have include_rule_name enabled, so its cache cannot be cleared by rule")
	}

	cache := getChannelAffinityCache()
	deleted, err := cache.DeleteByPrefix(ruleName)
	if err != nil {
		common.SysError(common.LogText("channel affinity cache delete many failed: err=%v", err))
		return 0, common.NewMessage("Network connection failed or server not responding")
	}
	return deleted, nil
}

func matchAnyRegexCached(patterns []string, s string) bool {
	if len(patterns) == 0 || s == "" {
		return false
	}
	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		re, ok := channelAffinityRegexCache.Load(pattern)
		if !ok {
			compiled, err := regexp.Compile(pattern)
			if err != nil {
				continue
			}
			re = compiled
			channelAffinityRegexCache.Store(pattern, re)
		}
		if re.(*regexp.Regexp).MatchString(s) {
			return true
		}
	}
	return false
}

func matchAnyIncludeFold(patterns []string, s string) bool {
	if len(patterns) == 0 || s == "" {
		return false
	}
	sLower := strings.ToLower(s)
	for _, p := range patterns {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.Contains(sLower, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

func extractChannelAffinityValue(c *gin.Context, src operation_setting.ChannelAffinityKeySource) string {
	switch src.Type {
	case "context_int":
		if src.Key == "" {
			return ""
		}
		v := c.GetInt(src.Key)
		if v <= 0 {
			return ""
		}
		return strconv.Itoa(v)
	case "context_string":
		if src.Key == "" {
			return ""
		}
		return strings.TrimSpace(c.GetString(src.Key))
	case "request_header":
		if c == nil || c.Request == nil || src.Key == "" {
			return ""
		}
		return strings.TrimSpace(c.Request.Header.Get(src.Key))
	case "gjson":
		if src.Path == "" {
			return ""
		}
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return ""
		}
		values, err := common.ReadBodyJSONFields(storage, src.Path)
		if err != nil {
			return ""
		}
		res := values[0]
		if !res.Exists() {
			return ""
		}
		switch res.Type {
		case ojson.String, ojson.Number, ojson.True, ojson.False:
			return strings.TrimSpace(res.String())
		default:
			return strings.TrimSpace(res.Raw)
		}
	default:
		return ""
	}
}

func buildChannelAffinityCacheKeySuffix(rule operation_setting.ChannelAffinityRule, modelName string, usingGroup string, affinityValue string) string {
	parts := make([]string, 0, 4)
	if rule.IncludeRuleName && rule.Name != "" {
		parts = append(parts, rule.Name)
	}
	if rule.IncludeModelName && modelName != "" {
		parts = append(parts, modelName)
	}
	if rule.IncludeUsingGroup && usingGroup != "" {
		parts = append(parts, usingGroup)
	}
	parts = append(parts, affinityValue)
	return strings.Join(parts, ":")
}

func setChannelAffinityContext(c *gin.Context, meta channelAffinityMeta) {
	c.Set(ginKeyChannelAffinityCacheKey, meta.CacheKey)
	c.Set(ginKeyChannelAffinityTTLSeconds, meta.TTLSeconds)
	c.Set(ginKeyChannelAffinityMeta, meta)
}

func getChannelAffinityContext(c *gin.Context) (string, int, bool) {
	keyAny, ok := c.Get(ginKeyChannelAffinityCacheKey)
	if !ok {
		return "", 0, false
	}
	key, ok := keyAny.(string)
	if !ok || key == "" {
		return "", 0, false
	}
	ttlAny, ok := c.Get(ginKeyChannelAffinityTTLSeconds)
	if !ok {
		return key, 0, true
	}
	ttlSeconds, _ := ttlAny.(int)
	return key, ttlSeconds, true
}

func getChannelAffinityMeta(c *gin.Context) (channelAffinityMeta, bool) {
	anyMeta, ok := c.Get(ginKeyChannelAffinityMeta)
	if !ok {
		return channelAffinityMeta{}, false
	}
	meta, ok := anyMeta.(channelAffinityMeta)
	if !ok {
		return channelAffinityMeta{}, false
	}
	return meta, true
}

func GetChannelAffinityStatsContext(c *gin.Context) (ChannelAffinityStatsContext, bool) {
	if c == nil {
		return ChannelAffinityStatsContext{}, false
	}
	meta, ok := getChannelAffinityMeta(c)
	if !ok {
		return ChannelAffinityStatsContext{}, false
	}
	ruleName := strings.TrimSpace(meta.RuleName)
	keyFp := strings.TrimSpace(meta.KeyFingerprint)
	usingGroup := strings.TrimSpace(meta.UsingGroup)
	if ruleName == "" || keyFp == "" {
		return ChannelAffinityStatsContext{}, false
	}
	ttlSeconds := int64(meta.TTLSeconds)
	if ttlSeconds <= 0 {
		return ChannelAffinityStatsContext{}, false
	}
	return ChannelAffinityStatsContext{
		RuleName:       ruleName,
		UsingGroup:     usingGroup,
		KeyFingerprint: keyFp,
		TTLSeconds:     ttlSeconds,
	}, true
}

func affinityFingerprint(s string) string {
	if s == "" {
		return ""
	}
	hex := common.Sha1([]byte(s))
	if len(hex) >= 8 {
		return hex[:8]
	}
	return hex
}

func buildChannelAffinityKeyHint(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if len(s) <= 12 {
		return s
	}
	return s[:4] + "..." + s[len(s)-4:]
}

func cloneStringAnyMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return map[string]any{}
	}
	dst := make(map[string]any, len(src))
	maps.Copy(dst, src)
	return dst
}

func mergeChannelOverride(base map[string]any, tpl map[string]any) map[string]any {
	if len(base) == 0 && len(tpl) == 0 {
		return map[string]any{}
	}
	if len(tpl) == 0 {
		return base
	}
	out := cloneStringAnyMap(base)
	for k, v := range tpl {
		if strings.EqualFold(strings.TrimSpace(k), "operations") {
			baseOps, hasBaseOps := extractParamOperations(out[k])
			tplOps, hasTplOps := extractParamOperations(v)
			if hasTplOps {
				if hasBaseOps {
					out[k] = append(tplOps, baseOps...)
				} else {
					out[k] = tplOps
				}
				continue
			}
		}
		if _, exists := out[k]; exists {
			continue
		}
		out[k] = v
	}
	return out
}

func extractParamOperations(value any) ([]any, bool) {
	switch ops := value.(type) {
	case []any:
		if len(ops) == 0 {
			return []any{}, true
		}
		cloned := make([]any, 0, len(ops))
		cloned = append(cloned, ops...)
		return cloned, true
	case []map[string]any:
		cloned := make([]any, 0, len(ops))
		for _, op := range ops {
			cloned = append(cloned, op)
		}
		return cloned, true
	default:
		return nil, false
	}
}

func appendChannelAffinityTemplateAdminInfo(c *gin.Context, meta channelAffinityMeta) {
	if c == nil {
		return
	}
	if len(meta.ParamTemplate) == 0 {
		return
	}

	templateInfo := map[string]any{
		"applied":             true,
		"rule_name":           meta.RuleName,
		"param_override_keys": len(meta.ParamTemplate),
	}
	if anyInfo, ok := c.Get(ginKeyChannelAffinityLogInfo); ok {
		if info, ok := anyInfo.(map[string]any); ok {
			info["override_template"] = templateInfo
			c.Set(ginKeyChannelAffinityLogInfo, info)
			return
		}
	}
	c.Set(ginKeyChannelAffinityLogInfo, map[string]any{
		"reason":            meta.RuleName,
		"rule_name":         meta.RuleName,
		"using_group":       meta.UsingGroup,
		"model":             meta.ModelName,
		"request_path":      meta.RequestPath,
		"key_source":        meta.KeySourceType,
		"key_key":           meta.KeySourceKey,
		"key_path":          meta.KeySourcePath,
		"key_hint":          meta.KeyHint,
		"key_fp":            meta.KeyFingerprint,
		"override_template": templateInfo,
	})
}

// ApplyChannelAffinityOverrideTemplate merges per-rule channel override templates onto the selected channel override config.
func ApplyChannelAffinityOverrideTemplate(c *gin.Context, paramOverride map[string]any) (map[string]any, bool) {
	if c == nil {
		return paramOverride, false
	}
	meta, ok := getChannelAffinityMeta(c)
	if !ok {
		return paramOverride, false
	}
	if len(meta.ParamTemplate) == 0 {
		return paramOverride, false
	}

	mergedParam := mergeChannelOverride(paramOverride, meta.ParamTemplate)
	appendChannelAffinityTemplateAdminInfo(c, meta)
	return mergedParam, true
}

func GetPreferredChannelByAffinity(c *gin.Context, modelName string, usingGroup string) (int, bool) {
	setting := operation_setting.GetChannelAffinitySetting()
	state := RequestPolicy(c)
	if setting == nil || !setting.Enabled {
		return 0, false
	}
	path := ""
	if c != nil && c.Request != nil && c.Request.URL != nil {
		path = c.Request.URL.Path
	}
	userAgent := ""
	if c != nil && c.Request != nil {
		userAgent = c.Request.UserAgent()
	}

	for _, rule := range setting.Rules {
		if !matchAnyRegexCached(rule.ModelRegex, modelName) {
			continue
		}
		if len(rule.PathRegex) > 0 && !matchAnyRegexCached(rule.PathRegex, path) {
			continue
		}
		if len(rule.UserAgentInclude) > 0 && !matchAnyIncludeFold(rule.UserAgentInclude, userAgent) {
			continue
		}
		var affinityValue string
		var usedSource operation_setting.ChannelAffinityKeySource
		for _, src := range rule.KeySources {
			affinityValue = extractChannelAffinityValue(c, src)
			if affinityValue != "" {
				usedSource = src
				break
			}
		}
		if affinityValue == "" {
			continue
		}
		if rule.ValueRegex != "" && !matchAnyRegexCached([]string{rule.ValueRegex}, affinityValue) {
			continue
		}

		ttlSeconds := rule.TTLSeconds
		if ttlSeconds <= 0 {
			ttlSeconds = setting.DefaultTTLSeconds
		}
		cacheKeySuffix := buildChannelAffinityCacheKeySuffix(rule, modelName, usingGroup, affinityValue)
		cacheKeyFull := channelAffinityCacheNamespace + ":" + cacheKeySuffix
		state.SessionMode, state.SessionModeSource = EffectiveSessionMode(setting, rule)
		state.RuleName = rule.Name
		setChannelAffinityContext(c, channelAffinityMeta{
			CacheKey:       cacheKeyFull,
			TTLSeconds:     ttlSeconds,
			RuleName:       rule.Name,
			SkipRetry:      state.SessionMode == "strict",
			ParamTemplate:  cloneStringAnyMap(rule.ParamOverrideTemplate),
			KeySourceType:  strings.TrimSpace(usedSource.Type),
			KeySourceKey:   strings.TrimSpace(usedSource.Key),
			KeySourcePath:  strings.TrimSpace(usedSource.Path),
			KeyHint:        buildChannelAffinityKeyHint(affinityValue),
			KeyFingerprint: affinityFingerprint(affinityValue),
			UsingGroup:     usingGroup,
			ModelName:      modelName,
			RequestPath:    path,
		})
		state.AddEvent(PolicyEvent{Decision: PolicyDecision{Action: "match", Reason: "session_rule_matched", Source: "session_rule"}})
		if state.SessionMode == "off" {
			return 0, false
		}

		affinityState, found, err := getChannelAffinityCache().Get(cacheKeySuffix)
		if err != nil {
			common.SysError(common.LogText("channel affinity cache get failed: key=%s, err=%v", cacheKeyFull, err))
			return 0, false
		}
		c.Set(ginKeyChannelAffinityState, channelAffinityRequestState{
			State: affinityState,
			Found: found,
		})
		if found {
			return affinityState.ChannelID, true
		}
		if setting.FRTOptimizationEnabled {
			if channelID, selected := getPreferredChannelByFRT(c, modelName, usingGroup); selected {
				return channelID, true
			}
		}
		return 0, false
	}
	return 0, false
}

func ShouldSkipRetryAfterChannelAffinityFailure(c *gin.Context) bool {
	if c == nil {
		return false
	}
	v, ok := c.Get(ginKeyChannelAffinitySkipRetry)
	if ok {
		b, ok := v.(bool)
		if ok {
			return b
		}
	}
	meta, ok := getChannelAffinityMeta(c)
	if !ok {
		return false
	}
	return meta.SkipRetry
}

func ClearCurrentChannelAffinityCache(c *gin.Context) bool {
	if c == nil {
		return false
	}
	cacheKey, _, ok := getChannelAffinityContext(c)
	if !ok || cacheKey == "" {
		return false
	}

	requestState, hasState := getChannelAffinityRequestState(c)
	deleted := false
	var err error
	if hasState && requestState.Found {
		deleted, err = deleteChannelAffinityState(cacheKey, requestState.State)
		if err != nil {
			common.SysError(common.LogText("channel affinity cache delete current failed: err=%v", err))
		}
	}
	c.Set(ginKeyChannelAffinityState, channelAffinityRequestState{})
	c.Set(ginKeyChannelAffinitySelection, nil)
	c.Set(ginKeyChannelAffinityProbeID, 0)
	c.Set(ginKeyChannelAffinitySkipRetry, false)
	c.Set(ginKeyChannelAffinityRetryOffset, 0)
	return deleted
}

func ShouldKeepChannelAffinityOnChannelDisabled() bool {
	setting := operation_setting.GetChannelAffinitySetting()
	if setting == nil {
		return false
	}
	return setting.KeepOnChannelDisabled
}

func MarkChannelAffinityUsed(c *gin.Context, selectedGroup string, channelID int, priorities ...int64) {
	if c == nil || channelID <= 0 {
		return
	}
	priority := int64(0)
	if len(priorities) > 0 {
		priority = priorities[0]
	}
	meta, ok := getChannelAffinityMeta(c)
	if !ok {
		return
	}
	requestState, hasRequestState := getChannelAffinityRequestState(c)
	selection := channelAffinitySelection{
		Group:       selectedGroup,
		Priority:    priority,
		AffinityHit: hasRequestState && requestState.Found && requestState.State.ChannelID == channelID,
	}
	c.Set(ginKeyChannelAffinitySelection, selection)
	c.Set(ginKeyChannelAffinitySkipRetry, meta.SkipRetry)
	if selection.AffinityHit {
		// The affinity attempt consumes retry budget without visiting a priority tier.
		c.Set(ginKeyChannelAffinityRetryOffset, 1)
	}
	info := map[string]any{
		"reason":         meta.RuleName,
		"rule_name":      meta.RuleName,
		"using_group":    meta.UsingGroup,
		"selected_group": selectedGroup,
		"model":          meta.ModelName,
		"request_path":   meta.RequestPath,
		"channel_id":     channelID,
		"priority":       priority,
		"key_source":     meta.KeySourceType,
		"key_key":        meta.KeySourceKey,
		"key_path":       meta.KeySourcePath,
		"key_hint":       meta.KeyHint,
		"key_fp":         meta.KeyFingerprint,
	}
	c.Set(ginKeyChannelAffinityLogInfo, info)
}

func getChannelAffinitySelection(c *gin.Context) (channelAffinitySelection, bool) {
	if c == nil {
		return channelAffinitySelection{}, false
	}
	value, ok := c.Get(ginKeyChannelAffinitySelection)
	if !ok {
		return channelAffinitySelection{}, false
	}
	selection, ok := value.(channelAffinitySelection)
	if !ok {
		return channelAffinitySelection{}, false
	}
	return selection, true
}

func getChannelAffinityRequestState(c *gin.Context) (channelAffinityRequestState, bool) {
	if c == nil {
		return channelAffinityRequestState{}, false
	}
	value, ok := c.Get(ginKeyChannelAffinityState)
	if !ok {
		return channelAffinityRequestState{}, false
	}
	requestState, ok := value.(channelAffinityRequestState)
	return requestState, ok
}

func TryClaimHigherPriorityAffinityProbe(c *gin.Context, selectedGroup string, preferred *model.Channel) *model.Channel {
	if c == nil || preferred == nil || selectedGroup == "" {
		return nil
	}
	setting := operation_setting.GetChannelAffinitySetting()
	if setting == nil || !setting.Enabled || !setting.OptimizationEnabled || setting.FRTOptimizationEnabled {
		return nil
	}
	meta, hasMeta := getChannelAffinityMeta(c)
	requestState, hasState := getChannelAffinityRequestState(c)
	if !hasMeta || !hasState || !requestState.Found ||
		requestState.State.ChannelID != preferred.Id {
		return nil
	}

	now := time.Now()
	nowMillis := now.UnixMilli()
	if requestState.State.NextProbeAt > nowMillis {
		return nil
	}

	nextProbeAt := now.Add(channelAffinityProbeInterval(setting)).UnixMilli()
	claimed, err := claimChannelAffinityProbe(meta.CacheKey, requestState.State, nowMillis, nextProbeAt)
	if err != nil {
		common.SysError(fmt.Sprintf("channel affinity probe claim failed: key=%s, err=%v", meta.CacheKey, err))
		return nil
	}
	if !claimed {
		return nil
	}

	next, err := model.GetRandomSatisfiedChannelAtNextHigherPriority(
		selectedGroup,
		meta.ModelName,
		preferred.GetPriority(),
		channelSelectionFilters(c, meta.RequestPath),
	)
	if err != nil {
		common.SysError(fmt.Sprintf(
			"channel affinity upward probe lookup failed: group=%s, model=%s, err=%v",
			selectedGroup,
			meta.ModelName,
			err,
		))
		return nil
	}
	if next != nil {
		c.Set(ginKeyChannelAffinityProbeID, next.Id)
	}
	return next
}

func appendChannelAffinityAdminInfo(c *gin.Context, other *model.LogOther, requestSucceeded bool) {
	if c == nil || other == nil {
		return
	}
	anyInfo, ok := c.Get(ginKeyChannelAffinityLogInfo)
	if !ok || anyInfo == nil {
		return
	}
	info, ok := anyInfo.(map[string]interface{})
	if !ok {
		other.SetAdmin("channel_affinity", anyInfo)
		return
	}
	probeChannelID := c.GetInt(ginKeyChannelAffinityProbeID)
	if probeChannelID > 0 {
		requestState, hasState := getChannelAffinityRequestState(c)
		if hasState && requestState.Found {
			info["event"] = "upward_probe"
			info["from_channel_id"] = requestState.State.ChannelID
			info["to_channel_id"] = probeChannelID
			info["probe_succeeded"] = requestSucceeded && c.GetInt("channel_id") == probeChannelID
		}
	}
	other.SetAdmin("channel_affinity", info)
}

// AppendChannelAffinityAdminInfo records affinity metadata on a successful
// request log. The metadata is kept in LogOther.admin_info so it is not
// exposed to regular users.
func AppendChannelAffinityAdminInfo(c *gin.Context, other *model.LogOther) {
	appendChannelAffinityAdminInfo(c, other, true)
}

// AppendChannelAffinityErrorAdminInfo records affinity metadata on an error
// request log and marks any claimed probe as unsuccessful.
func AppendChannelAffinityErrorAdminInfo(c *gin.Context, other *model.LogOther) {
	appendChannelAffinityAdminInfo(c, other, false)
}

// RefreshChannelAffinityForConnection keeps an active connection's binding alive
// without reverting a channel switch scheduled for the next connection.
func RefreshChannelAffinityForConnection(c *gin.Context, channelID int) {
	if state, ok := getChannelAffinityRequestState(c); ok && state.Found && state.State.ChannelID != channelID {
		return
	}
	RecordChannelAffinity(c, channelID)
}

func RecordChannelAffinity(c *gin.Context, channelID int) {
	if channelID <= 0 {
		return
	}
	setting := operation_setting.GetChannelAffinitySetting()
	if RequestPolicy(c).SessionMode == "off" {
		return
	}
	if setting == nil || !setting.Enabled {
		return
	}
	if setting.SwitchOnSuccess && c != nil {
		if successChannelID := c.GetInt("channel_id"); successChannelID > 0 {
			channelID = successChannelID
		}
	} else if c != nil {
		probeChannelID := c.GetInt(ginKeyChannelAffinityProbeID)
		successChannelID := c.GetInt("channel_id")
		if probeChannelID > 0 && successChannelID > 0 && successChannelID != probeChannelID {
			requestState, ok := getChannelAffinityRequestState(c)
			if ok && requestState.Found {
				channelID = requestState.State.ChannelID
			}
		}
	}
	cacheKey, ttlSeconds, ok := getChannelAffinityContext(c)
	if !ok {
		return
	}
	if ttlSeconds <= 0 {
		ttlSeconds = setting.DefaultTTLSeconds
	}
	if ttlSeconds <= 0 {
		ttlSeconds = 3600
	}
	requestState, hasState := getChannelAffinityRequestState(c)
	if !hasState {
		return
	}

	now := time.Now()
	ttl := time.Duration(ttlSeconds) * time.Second
	idleExpiresAt := now.Add(ttl).UnixMilli()
	if !requestState.Found {
		versionEpoch, versionSeq := nextChannelAffinityVersion()
		state := channelAffinityState{
			ChannelID:     channelID,
			VersionEpoch:  versionEpoch,
			VersionSeq:    versionSeq,
			NextProbeAt:   now.Add(channelAffinityProbeInterval(setting)).UnixMilli(),
			IdleExpiresAt: idleExpiresAt,
		}
		if setting.FRTOptimizationEnabled {
			if value, exists := c.Get(ginKeyChannelAffinityFirstFRT); exists {
				if observation, valid := value.(channelAffinityFRTInitialObservation); valid && observation.ChannelID == channelID {
					initialScope := channelAffinityFRTScopeState{channelAffinityFRTScope: observation.Scope, LastObservedAt: observation.ObservedAt.UnixMilli()}
					initialScope.Channels = []channelAffinityFRTChannelScore{{ChannelID: channelID, LastObservedAt: observation.ObservedAt.UnixMilli(), Samples: []channelAffinityFRTSample{{FRTMs: float64(observation.FRTMs), ObservedAt: observation.ObservedAt.UnixMilli()}}}}
					if float64(observation.FRTMs) >= channelAffinityFRTExplosionMs {
						initialScope.ConsecutiveSlow = 1
						initialScope.EpisodeVisitedChannel = []int{channelID}
						initialScope.EpisodeSlowAt = map[int]int64{channelID: observation.ObservedAt.UnixMilli()}
					}
					state.FRT = &channelAffinityFRTState{Scopes: []channelAffinityFRTScopeState{initialScope}}
				}
			}
		}
		if _, err := createChannelAffinityState(cacheKey, state, ttl); err != nil {
			common.SysError(fmt.Sprintf("channel affinity cache create failed: key=%s, err=%v", cacheKey, err))
		}
		return
	}

	if _, err := persistSuccessfulChannelAffinity(cacheKey, requestState.State, channelID, ttl, setting); err != nil {
		common.SysError(fmt.Sprintf("channel affinity cache success write failed: key=%s, err=%v", cacheKey, err))
	}
}

const channelAffinitySuccessWriteAttempts = 3

// persistSuccessfulChannelAffinity preserves the native affinity write rules
// while merging with a concurrent FRT update. FRT stores its observations in
// the same versioned affinity value, so a successful FRT write can advance the
// version before the outer middleware records the request's successful channel.
// A CAS miss is retried from the latest state only while the affinity channel
// is still the one observed at request start. If another routing decision has
// already changed the channel, that newer decision wins and must not be
// overwritten by this request.
func persistSuccessfulChannelAffinity(cacheKey string, expected channelAffinityState, channelID int, ttl time.Duration, setting *operation_setting.ChannelAffinitySetting) (bool, error) {
	if cacheKey == "" || channelID <= 0 || ttl <= 0 || setting == nil {
		return false, nil
	}

	for attempt := 0; attempt < channelAffinitySuccessWriteAttempts; attempt++ {
		now := time.Now()
		idleExpiresAt := now.Add(ttl).UnixMilli()

		if channelID == expected.ChannelID {
			updated, err := refreshChannelAffinityState(cacheKey, expected, idleExpiresAt, ttl)
			if err != nil {
				return false, err
			}
			if updated {
				return true, nil
			}
		} else {
			replacement := expected
			replacement.ChannelID = channelID
			replacement.NextProbeAt = now.Add(channelAffinityProbeInterval(setting)).UnixMilli()
			replacement.IdleExpiresAt = idleExpiresAt
			if replacement.FRT != nil {
				replacement.FRT = cloneChannelAffinityFRTStateV2(replacement.FRT)
				for i := range replacement.FRT.Scopes {
					pending := replacement.FRT.Scopes[i].PendingSwitch
					if pending != nil && pending.ToChannelID != channelID {
						replacement.FRT.Scopes[i].PendingSwitch = nil
					}
				}
			}
			// The native affinity writer changes only the selected channel and
			// expiry metadata. It preserves all FRT observations, but drops a
			// pending UI marker when native routing selected a different target.
			versionEpoch, versionSeq := nextChannelAffinityVersion()
			replacement.VersionEpoch = versionEpoch
			replacement.VersionSeq = versionSeq

			updated, err := switchChannelAffinityState(cacheKey, expected, replacement, ttl)
			if err != nil {
				return false, err
			}
			if updated {
				return true, nil
			}
		}

		latest, found, err := getChannelAffinityCache().Get(cacheKey)
		if err != nil {
			return false, err
		}
		if !found || latest.ChannelID != expected.ChannelID {
			// Missing state or a different channel means the request no longer
			// owns the affinity transition. Keep the newer routing decision.
			return false, nil
		}
		expected = latest
	}

	return false, fmt.Errorf("channel affinity success write CAS conflict after %d attempts", channelAffinitySuccessWriteAttempts)
}

// RecordChannelAffinityFRT records a real attempt and updates the affinity
// decision for the next request when this attempt owns that session.
func RecordChannelAffinityFRT(c *gin.Context, relayInfo *relaycommon.RelayInfo, channelID int) {
	setting := operation_setting.GetChannelAffinitySetting()
	if c == nil || relayInfo == nil || setting == nil || !setting.Enabled || !setting.FRTOptimizationEnabled || channelID <= 0 {
		return
	}
	frtMs, ok := relayInfo.FRTMilliseconds()
	if !ok || frtMs < 0 {
		return
	}
	meta, hasMeta := getChannelAffinityMeta(c)
	selection, hasSelection := getChannelAffinitySelection(c)
	scope := channelAffinityFRTScope{ModelName: relayInfo.OriginModelName, RequestPath: requestPathFromContext(c), Stream: relayInfo.GetIsStream()}
	if hasMeta && meta.ModelName != "" {
		scope.ModelName = meta.ModelName
	}
	if hasSelection {
		scope.Group = selection.Group
	}
	if scope.ModelName == "" || scope.RequestPath == "" {
		return
	}
	if err := recordChannelAffinityFRTGlobalObservation(scope, channelID, float64(frtMs), relayInfo.FirstResponseTime); err != nil {
		common.SysError(fmt.Sprintf("channel affinity global frt observation failed: channel=%d, err=%v", channelID, err))
	}
	if !hasMeta || !hasSelection || selection.Group == "" || c.GetInt(ginKeyChannelAffinityProbeID) > 0 || c.GetInt("channel_id") != channelID {
		return
	}
	requestState, hasState := getChannelAffinityRequestState(c)
	observeOnly := false
	if relayInfo.RetryIndex != 0 {
		// A retry success is useful real FRT evidence, but it must not replace
		// the current affinity target by itself.
		retryChannel, channelErr := model.CacheGetChannel(channelID)
		if channelErr != nil || retryChannel == nil ||
			!model.IsChannelEnabledForGroupModel(selection.Group, meta.ModelName, channelID) {
			return
		}
		observeOnly = true
	} else if hasState && requestState.Found && requestState.State.ChannelID != channelID {
		// A persistent connection can still use the previous affinity channel.
		// Keep its real latency samples without undoing the newer selection.
		observeOnly = true
	}

	if !hasState || !requestState.Found {
		if relayInfo.RetryIndex == 0 {
			c.Set(ginKeyChannelAffinityFirstFRT, channelAffinityFRTInitialObservation{Scope: scope, ChannelID: channelID, FRTMs: frtMs, ObservedAt: relayInfo.FirstResponseTime})
		}
		return
	}

	recordChannelAffinityFRTStateV2WithScope(c, setting, meta, selection, scope, channelID, frtMs, requestState.State, observeOnly, true)
}

func channelAffinityFRTProbeCount(setting *operation_setting.ChannelAffinitySetting) int {
	if setting == nil || setting.FRTProbeCount < 1 {
		return channelAffinityFRTSlowCountThreshold
	}
	if setting.FRTProbeCount > 10 {
		return 10
	}
	return setting.FRTProbeCount
}

func channelAffinityFRTProbeCooldownSeconds(setting *operation_setting.ChannelAffinitySetting) int {
	if setting == nil || setting.FRTProbeCooldownSeconds < 1 {
		return int(channelAffinityFRTProbeCooldown / time.Second)
	}
	if setting.FRTProbeCooldownSeconds > 3600 {
		return 3600
	}
	return setting.FRTProbeCooldownSeconds
}

func appendUniqueChannelID(ids []int, id int) []int {
	for _, existing := range ids {
		if existing == id {
			return ids
		}
	}
	return append(ids, id)
}

func setChannelAffinityFRTAdminInfo(c *gin.Context, frtInfo map[string]interface{}) {
	if c == nil || len(frtInfo) == 0 {
		return
	}
	if anyInfo, ok := c.Get(ginKeyChannelAffinityLogInfo); ok {
		if info, ok := anyInfo.(map[string]interface{}); ok {
			info["frt_optimization"] = frtInfo
			c.Set(ginKeyChannelAffinityLogInfo, info)
			return
		}
	}
	c.Set(ginKeyChannelAffinityLogInfo, map[string]interface{}{"frt_optimization": frtInfo})
}

type ChannelAffinityUsageCacheStats struct {
	RuleName            string `json:"rule_name"`
	UsingGroup          string `json:"using_group"`
	KeyFingerprint      string `json:"key_fp"`
	CachedTokenRateMode string `json:"cached_token_rate_mode"`

	Hit           int64 `json:"hit"`
	Total         int64 `json:"total"`
	WindowSeconds int64 `json:"window_seconds"`

	PromptTokens         int64 `json:"prompt_tokens"`
	CompletionTokens     int64 `json:"completion_tokens"`
	TotalTokens          int64 `json:"total_tokens"`
	CachedTokens         int64 `json:"cached_tokens"`
	PromptCacheHitTokens int64 `json:"prompt_cache_hit_tokens"`
	LastSeenAt           int64 `json:"last_seen_at"`
}

type ChannelAffinityUsageCacheCounters struct {
	CachedTokenRateMode string `json:"cached_token_rate_mode"`

	Hit           int64 `json:"hit"`
	Total         int64 `json:"total"`
	WindowSeconds int64 `json:"window_seconds"`

	PromptTokens         int64 `json:"prompt_tokens"`
	CompletionTokens     int64 `json:"completion_tokens"`
	TotalTokens          int64 `json:"total_tokens"`
	CachedTokens         int64 `json:"cached_tokens"`
	PromptCacheHitTokens int64 `json:"prompt_cache_hit_tokens"`
	LastSeenAt           int64 `json:"last_seen_at"`
}

var channelAffinityUsageCacheStatsLocks [64]sync.Mutex

// ObserveChannelAffinityUsageCacheByRelayFormat records usage cache stats with a stable rate mode derived from relay format.
func ObserveChannelAffinityUsageCacheByRelayFormat(c *gin.Context, usage *dto.Usage, relayFormat types.RelayFormat) {
	ObserveChannelAffinityUsageCacheFromContext(c, usage, cachedTokenRateModeByRelayFormat(relayFormat))
}

func ObserveChannelAffinityUsageCacheFromContext(c *gin.Context, usage *dto.Usage, cachedTokenRateMode string) {
	statsCtx, ok := GetChannelAffinityStatsContext(c)
	if !ok {
		return
	}
	observeChannelAffinityUsageCache(statsCtx, usage, cachedTokenRateMode)
}

func GetChannelAffinityUsageCacheStats(ruleName, usingGroup, keyFp string) ChannelAffinityUsageCacheStats {
	ruleName = strings.TrimSpace(ruleName)
	usingGroup = strings.TrimSpace(usingGroup)
	keyFp = strings.TrimSpace(keyFp)

	entryKey := channelAffinityUsageCacheEntryKey(ruleName, usingGroup, keyFp)
	if entryKey == "" {
		return ChannelAffinityUsageCacheStats{
			RuleName:       ruleName,
			UsingGroup:     usingGroup,
			KeyFingerprint: keyFp,
		}
	}

	cache := getChannelAffinityUsageCacheStatsCache()
	v, found, err := cache.Get(entryKey)
	if err != nil || !found {
		return ChannelAffinityUsageCacheStats{
			RuleName:       ruleName,
			UsingGroup:     usingGroup,
			KeyFingerprint: keyFp,
		}
	}
	return ChannelAffinityUsageCacheStats{
		CachedTokenRateMode:  v.CachedTokenRateMode,
		RuleName:             ruleName,
		UsingGroup:           usingGroup,
		KeyFingerprint:       keyFp,
		Hit:                  v.Hit,
		Total:                v.Total,
		WindowSeconds:        v.WindowSeconds,
		PromptTokens:         v.PromptTokens,
		CompletionTokens:     v.CompletionTokens,
		TotalTokens:          v.TotalTokens,
		CachedTokens:         v.CachedTokens,
		PromptCacheHitTokens: v.PromptCacheHitTokens,
		LastSeenAt:           v.LastSeenAt,
	}
}

func observeChannelAffinityUsageCache(statsCtx ChannelAffinityStatsContext, usage *dto.Usage, cachedTokenRateMode string) {
	entryKey := channelAffinityUsageCacheEntryKey(statsCtx.RuleName, statsCtx.UsingGroup, statsCtx.KeyFingerprint)
	if entryKey == "" {
		return
	}

	windowSeconds := statsCtx.TTLSeconds
	if windowSeconds <= 0 {
		return
	}

	cache := getChannelAffinityUsageCacheStatsCache()
	ttl := time.Duration(windowSeconds) * time.Second

	lock := channelAffinityUsageCacheStatsLock(entryKey)
	lock.Lock()
	defer lock.Unlock()

	prev, found, err := cache.Get(entryKey)
	if err != nil {
		return
	}
	next := prev
	if !found {
		next = ChannelAffinityUsageCacheCounters{}
	}
	currentMode := normalizeCachedTokenRateMode(cachedTokenRateMode)
	if currentMode != "" {
		if next.CachedTokenRateMode == "" {
			next.CachedTokenRateMode = currentMode
		} else if next.CachedTokenRateMode != currentMode && next.CachedTokenRateMode != cacheTokenRateModeMixed {
			next.CachedTokenRateMode = cacheTokenRateModeMixed
		}
	}
	next.Total++
	hit, cachedTokens, promptCacheHitTokens := usageCacheSignals(usage)
	if hit {
		next.Hit++
	}
	next.WindowSeconds = windowSeconds
	next.LastSeenAt = time.Now().Unix()
	next.CachedTokens += cachedTokens
	next.PromptCacheHitTokens += promptCacheHitTokens
	next.PromptTokens += int64(usagePromptTokens(usage))
	next.CompletionTokens += int64(usageCompletionTokens(usage))
	next.TotalTokens += int64(usageTotalTokens(usage))
	_ = cache.SetWithTTL(entryKey, next, ttl)
}

func normalizeCachedTokenRateMode(mode string) string {
	switch mode {
	case cacheTokenRateModeCachedOverPrompt:
		return cacheTokenRateModeCachedOverPrompt
	case cacheTokenRateModeCachedOverPromptPlusCached:
		return cacheTokenRateModeCachedOverPromptPlusCached
	case cacheTokenRateModeMixed:
		return cacheTokenRateModeMixed
	default:
		return ""
	}
}

func cachedTokenRateModeByRelayFormat(relayFormat types.RelayFormat) string {
	switch relayFormat {
	case types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses, types.RelayFormatOpenAIResponsesCompaction:
		return cacheTokenRateModeCachedOverPrompt
	case types.RelayFormatClaude:
		return cacheTokenRateModeCachedOverPromptPlusCached
	default:
		return ""
	}
}

func channelAffinityUsageCacheEntryKey(ruleName, usingGroup, keyFp string) string {
	ruleName = strings.TrimSpace(ruleName)
	usingGroup = strings.TrimSpace(usingGroup)
	keyFp = strings.TrimSpace(keyFp)
	if ruleName == "" || keyFp == "" {
		return ""
	}
	return ruleName + "\n" + usingGroup + "\n" + keyFp
}

func usageCacheSignals(usage *dto.Usage) (hit bool, cachedTokens int64, promptCacheHitTokens int64) {
	if usage == nil {
		return false, 0, 0
	}

	cached := int64(0)
	if usage.PromptTokensDetails.CachedTokens > 0 {
		cached = int64(usage.PromptTokensDetails.CachedTokens)
	} else if usage.InputTokensDetails != nil && usage.InputTokensDetails.CachedTokens > 0 {
		cached = int64(usage.InputTokensDetails.CachedTokens)
	}
	pcht := int64(0)
	if usage.PromptCacheHitTokens > 0 {
		pcht = int64(usage.PromptCacheHitTokens)
	}
	return cached > 0 || pcht > 0, cached, pcht
}

func usagePromptTokens(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	if usage.PromptTokens > 0 {
		return usage.PromptTokens
	}
	return usage.InputTokens
}

func usageCompletionTokens(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	if usage.CompletionTokens > 0 {
		return usage.CompletionTokens
	}
	return usage.OutputTokens
}

func usageTotalTokens(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	if usage.TotalTokens > 0 {
		return usage.TotalTokens
	}
	pt := usagePromptTokens(usage)
	ct := usageCompletionTokens(usage)
	if pt > 0 || ct > 0 {
		return pt + ct
	}
	return 0
}

func getChannelAffinityUsageCacheStatsCache() *cachex.HybridCache[ChannelAffinityUsageCacheCounters] {
	channelAffinityUsageCacheStatsOnce.Do(func() {
		setting := operation_setting.GetChannelAffinitySetting()
		capacity := 100_000
		defaultTTLSeconds := 3600
		if setting != nil {
			if setting.MaxEntries > 0 {
				capacity = setting.MaxEntries
			}
			if setting.DefaultTTLSeconds > 0 {
				defaultTTLSeconds = setting.DefaultTTLSeconds
			}
		}

		channelAffinityUsageCacheStatsCache = cachex.NewHybridCache[ChannelAffinityUsageCacheCounters](cachex.HybridCacheConfig[ChannelAffinityUsageCacheCounters]{
			Namespace: cachex.Namespace(channelAffinityUsageCacheStatsNamespace),
			Redis:     common.RDB,
			RedisEnabled: func() bool {
				return common.RedisEnabled && common.RDB != nil
			},
			RedisCodec: cachex.JSONCodec[ChannelAffinityUsageCacheCounters]{},
			Memory: func() *hot.HotCache[string, ChannelAffinityUsageCacheCounters] {
				return hot.NewHotCache[string, ChannelAffinityUsageCacheCounters](hot.LRU, capacity).
					WithTTL(time.Duration(defaultTTLSeconds) * time.Second).
					WithJanitor().
					Build()
			},
		})
	})
	return channelAffinityUsageCacheStatsCache
}

func channelAffinityUsageCacheStatsLock(key string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	idx := h.Sum32() % uint32(len(channelAffinityUsageCacheStatsLocks))
	return &channelAffinityUsageCacheStatsLocks[idx]
}
