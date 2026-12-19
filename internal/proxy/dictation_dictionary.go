package proxy

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"antigravity-mobile/internal/config"
)

type dictationMappingRule struct {
	source      string
	sourceRunes []rune
	sourceLower []rune
	target      string
	pureASCII   bool
}

type dictationDictionarySnapshot struct {
	vocabulary []string
	rules      []dictationMappingRule
}

var (
	dictCacheMu   sync.RWMutex
	dictCachePath string
	dictCacheMod  int64
	dictCacheSize int64
	dictCacheSnap dictationDictionarySnapshot

	magpieCacheMu   sync.RWMutex
	magpieCachePath string
	magpieCacheMod  int64
	magpieCacheSize int64
	magpieCacheHost string
	magpieCacheKey  string
	magpieCacheName string
)

func normalizedOriginSchemeHost(rawURL string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	port := strings.TrimSpace(u.Port())
	if port != "" && !((scheme == "https" && port == "443") || (scheme == "http" && port == "80")) {
		return scheme + "://" + host + ":" + port, true
	}
	return scheme + "://" + host, true
}

const officialMagpieDeepSeekOrigin = "https://api.deepseek.com"

// resolveMagpieDeepSeekCredential hot-reads the active DeepSeek key from ~/.config/magpie/providers.json
// without ever persisting external keys into MGY's own config.
// Security invariant: the Magpie key is strictly bound to official https://api.deepseek.com and NEVER sent
// to any unrelated or non-official proxy URL, even if providers.json is modified.
func resolveMagpieDeepSeekCredential(targetBaseURL string) (apiKey, keyName string) {
	targetOrigin, ok := normalizedOriginSchemeHost(targetBaseURL)
	if !ok || targetOrigin != officialMagpieDeepSeekOrigin {
		return "", ""
	}

	path := strings.TrimSpace(os.Getenv("MGY_MAGPIE_PROVIDERS_PATH"))
	if strings.EqualFold(path, "none") || path == "-" {
		return "", ""
	}
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return "", ""
		}
		path = filepath.Join(home, ".config", "magpie", "providers.json")
	}

	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return "", ""
	}
	modNano := st.ModTime().UnixNano()
	size := st.Size()

	magpieCacheMu.RLock()
	if magpieCachePath == path && magpieCacheMod == modNano && magpieCacheSize == size {
		host, key, name := magpieCacheHost, magpieCacheKey, magpieCacheName
		magpieCacheMu.RUnlock()
		if key != "" && host == officialMagpieDeepSeekOrigin && host == targetOrigin {
			return key, name
		}
		return "", ""
	}
	magpieCacheMu.RUnlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var root struct {
		Providers []struct {
			ID      string `json:"id"`
			Key     string `json:"key"`
			KeyName string `json:"keyName"`
			Chat    string `json:"chat"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		return "", ""
	}

	var foundOrigin, foundKey, foundName string
	for _, pr := range root.Providers {
		if !strings.EqualFold(strings.TrimSpace(pr.ID), "deepseek") {
			continue
		}
		k := strings.TrimSpace(pr.Key)
		if k == "" {
			continue
		}
		chatURL := strings.TrimSpace(pr.Chat)
		if chatURL == "" {
			chatURL = officialMagpieDeepSeekOrigin + "/v1"
		}
		origin, valid := normalizedOriginSchemeHost(chatURL)
		if !valid || origin != officialMagpieDeepSeekOrigin {
			continue
		}
		foundOrigin = origin
		foundKey = k
		foundName = strings.TrimSpace(pr.KeyName)
		break
	}

	magpieCacheMu.Lock()
	magpieCachePath = path
	magpieCacheMod = modNano
	magpieCacheSize = size
	magpieCacheHost = foundOrigin
	magpieCacheKey = foundKey
	magpieCacheName = foundName
	magpieCacheMu.Unlock()

	if foundKey != "" && foundOrigin == officialMagpieDeepSeekOrigin && foundOrigin == targetOrigin {
		return foundKey, foundName
	}
	return "", ""
}

func activeDictationDictionaryPath() string {
	if env := strings.TrimSpace(os.Getenv("MGY_DICTATION_DICT_PATH")); env != "" {
		if strings.EqualFold(env, "none") || env == "-" {
			return ""
		}
		return env
	}
	return filepath.Join(config.GetDataDir(), "dictation_dictionary.txt")
}

func loadActiveDictationDictionary() dictationDictionarySnapshot {
	path := activeDictationDictionaryPath()
	if path == "" {
		return dictationDictionarySnapshot{}
	}
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return dictationDictionarySnapshot{}
	}
	modNano := st.ModTime().UnixNano()
	size := st.Size()

	dictCacheMu.RLock()
	if dictCachePath == path && dictCacheMod == modNano && dictCacheSize == size {
		snap := dictCacheSnap
		dictCacheMu.RUnlock()
		return snap
	}
	dictCacheMu.RUnlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return dictationDictionarySnapshot{}
	}
	snap := parseDictationDictionary(string(raw))

	dictCacheMu.Lock()
	dictCachePath = path
	dictCacheMod = modNano
	dictCacheSize = size
	dictCacheSnap = snap
	dictCacheMu.Unlock()
	return snap
}

func splitDictationMappingLine(line string) (lhs, rhs string, ok bool) {
	for _, sep := range []string{"->", "=>", "→", "=", "\t"} {
		if idx := strings.Index(line, sep); idx >= 0 {
			l := strings.TrimSpace(line[:idx])
			r := strings.TrimSpace(line[idx+len(sep):])
			if l != "" && r != "" {
				return l, r, true
			}
		}
	}
	return "", "", false
}

func extractDictationAppScope(rhs string) (target, appFilter string) {
	// Look for " @" near the end (e.g. "知微 @Antigravity, Multigravity, Jarvis").
	if idx := strings.LastIndex(rhs, " @"); idx > 0 {
		t := strings.TrimSpace(rhs[:idx])
		scope := strings.TrimSpace(rhs[idx+2:])
		if t != "" && scope != "" {
			return t, scope
		}
	}
	return strings.TrimSpace(rhs), ""
}

func dictationAppScopeMatchesMGY(appFilter string) bool {
	trimmed := strings.TrimSpace(appFilter)
	if trimmed == "" {
		return true
	}
	for _, part := range strings.Split(trimmed, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "antigravity", "multigravity", "mgy", "jarvis":
			return true
		}
	}
	return false
}

func isPureASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return len(s) > 0
}

func isASCIIWordChar(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func parseDictationDictionary(content string) dictationDictionarySnapshot {
	var vocab []string
	vocabSeen := make(map[string]struct{})
	ruleByLower := make(map[string]dictationMappingRule)

	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if lhs, rhs, ok := splitDictationMappingLine(line); ok {
			target, scope := extractDictationAppScope(rhs)
			if target == "" || !dictationAppScopeMatchesMGY(scope) {
				continue
			}
			for _, rawAlias := range strings.Split(lhs, "|") {
				alias := strings.TrimSpace(rawAlias)
				if alias == "" || strings.EqualFold(alias, target) {
					continue
				}
				lowerKey := strings.ToLower(alias)
				if _, exists := ruleByLower[lowerKey]; exists {
					continue
				}
				ruleByLower[lowerKey] = dictationMappingRule{
					source:      alias,
					sourceRunes: []rune(alias),
					sourceLower: []rune(lowerKey),
					target:      target,
					pureASCII:   isPureASCIIString(alias),
				}
			}
			// Also register the target term as a hotword for LLM context.
			lowerTarget := strings.ToLower(target)
			if _, seen := vocabSeen[lowerTarget]; !seen {
				vocabSeen[lowerTarget] = struct{}{}
				vocab = append(vocab, target)
			}
		} else {
			lowerTerm := strings.ToLower(line)
			if _, seen := vocabSeen[lowerTerm]; !seen {
				vocabSeen[lowerTerm] = struct{}{}
				vocab = append(vocab, line)
			}
		}
	}

	rules := make([]dictationMappingRule, 0, len(ruleByLower))
	for _, r := range ruleByLower {
		rules = append(rules, r)
	}
	sort.Slice(rules, func(i, j int) bool {
		if len(rules[i].sourceRunes) != len(rules[j].sourceRunes) {
			return len(rules[i].sourceRunes) > len(rules[j].sourceRunes)
		}
		return rules[i].source < rules[j].source
	})
	return dictationDictionarySnapshot{
		vocabulary: vocab,
		rules:      rules,
	}
}

// applyDictationDeterministicRules applies explicit mapping rules in a single non-cascading pass (longest source first).
// Pure-ASCII sources respect ASCII word boundaries so short aliases never corrupt unrelated English words.
func applyDictationDeterministicRules(text string, rules []dictationMappingRule) string {
	if text == "" || len(rules) == 0 {
		return text
	}
	runes := []rune(text)
	lowerRunes := make([]rune, len(runes))
	for i, r := range runes {
		lowerRunes[i] = unicode.ToLower(r)
	}

	var out strings.Builder
	out.Grow(len(text))

	for i := 0; i < len(runes); {
		matched := false
		for idx := range rules {
			r := &rules[idx]
			n := len(r.sourceLower)
			if i+n > len(runes) {
				continue
			}
			equal := true
			for k := 0; k < n; k++ {
				if lowerRunes[i+k] != r.sourceLower[k] {
					equal = false
					break
				}
			}
			if !equal {
				continue
			}
			if r.pureASCII {
				if i > 0 && isASCIIWordChar(runes[i-1]) {
					continue
				}
				if i+n < len(runes) && isASCIIWordChar(runes[i+n]) {
					continue
				}
			}
			out.WriteString(r.target)
			i += n
			matched = true
			break
		}
		if !matched {
			out.WriteRune(runes[i])
			i++
		}
	}
	return out.String()
}

func applyDictationDeterministicMappings(text string) string {
	snap := loadActiveDictationDictionary()
	if len(snap.rules) == 0 {
		return text
	}
	return applyDictationDeterministicRules(text, snap.rules)
}

func mergeDictationHotwords(userPrompt string) string {
	base := strings.TrimSpace(userPrompt)
	snap := loadActiveDictationDictionary()
	if len(snap.vocabulary) == 0 {
		return base
	}
	seen := make(map[string]struct{}, len(snap.vocabulary)+16)
	if base != "" {
		for _, tok := range strings.FieldsFunc(base, func(r rune) bool {
			return r == ',' || r == '，' || r == '、' || r == ';' || r == '；' || r == '\n'
		}) {
			t := strings.ToLower(strings.TrimSpace(tok))
			if t != "" {
				seen[t] = struct{}{}
			}
		}
	}
	const maxExtraTerms = 180
	var extra []string
	for _, term := range snap.vocabulary {
		key := strings.ToLower(strings.TrimSpace(term))
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		extra = append(extra, term)
		if len(extra) >= maxExtraTerms {
			break
		}
	}
	if len(extra) == 0 {
		return base
	}
	if base == "" {
		return strings.Join(extra, ", ")
	}
	return base + ", " + strings.Join(extra, ", ")
}

var dictationAssistantReplyPrefixes = []string{
	"好的，", "好的。", "好的！", "当然，", "当然。", "以下是", "这里是一个",
	"这里是", "为你", "为您", "作为ai", "作为一个", "我无法", "抱歉，我",
	"很抱歉", "可以的，", "sure,", "here is", "here's", "certainly",
}

func stripPunctAndSpaceLower(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.IsPunct(r) || unicode.IsSpace(r) || unicode.IsSymbol(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func stripTagEnvelope(s, openTag, closeTag string) string {
	if start := strings.Index(s, openTag); start >= 0 {
		rest := s[start+len(openTag):]
		if end := strings.Index(rest, closeTag); end >= 0 {
			return strings.TrimSpace(rest[:end])
		}
		return strings.TrimSpace(strings.ReplaceAll(rest, closeTag, ""))
	}
	if strings.Contains(s, closeTag) {
		return strings.TrimSpace(strings.ReplaceAll(s, closeTag, ""))
	}
	return s
}

// validateDictationRefineOutput guards against assistant replies, code fences, runaway bloat, or truncation.
func validateDictationRefineOutput(rawText, candidate string) (string, bool) {
	rawTrimmed := strings.TrimSpace(rawText)
	cleaned := strings.TrimSpace(candidate)
	cleaned = stripTagEnvelope(cleaned, "<output>", "</output>")
	cleaned = stripTagEnvelope(cleaned, "<transcript>", "</transcript>")

	for _, pair := range [][2]string{{"\"", "\""}, {"“", "”"}, {"「", "」"}} {
		if strings.HasPrefix(cleaned, pair[0]) && strings.HasSuffix(cleaned, pair[1]) &&
			len(cleaned) > len(pair[0])+len(pair[1]) &&
			!strings.HasPrefix(rawTrimmed, pair[0]) && !strings.HasSuffix(rawTrimmed, pair[1]) {
			cleaned = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(cleaned, pair[0]), pair[1]))
		}
	}
	if cleaned == "" {
		return rawTrimmed, false
	}
	if strings.Contains(cleaned, "```") && !strings.Contains(rawTrimmed, "```") {
		return rawTrimmed, false
	}
	if strings.Count(rawTrimmed, "\n") == 0 && strings.Count(cleaned, "\n") >= 2 {
		return rawTrimmed, false
	}

	normRaw := stripPunctAndSpaceLower(rawTrimmed)
	normOut := stripPunctAndSpaceLower(cleaned)
	lowerOut := strings.ToLower(cleaned)
	for _, prefix := range dictationAssistantReplyPrefixes {
		normPrefix := stripPunctAndSpaceLower(prefix)
		if strings.HasPrefix(lowerOut, prefix) && normPrefix != "" &&
			strings.HasPrefix(normOut, normPrefix) && !strings.HasPrefix(normRaw, normPrefix) {
			return rawTrimmed, false
		}
	}

	rawRunes := len([]rune(rawTrimmed))
	outRunes := len([]rune(cleaned))
	maxAllowed := rawRunes*2 + 32
	if maxAllowed < 68 {
		maxAllowed = 68
	}
	if outRunes > maxAllowed {
		return rawTrimmed, false
	}

	hasSelfCorrection := false
	for _, cue := range []string{"不对", "改成", "不是", "重新说", "算了"} {
		if strings.Contains(rawTrimmed, cue) {
			hasSelfCorrection = true
			break
		}
	}
	minAllowed := rawRunes / 4
	if minAllowed < 3 {
		minAllowed = 3
	}
	if rawRunes >= 16 && outRunes < minAllowed && !hasSelfCorrection {
		return rawTrimmed, false
	}

	return cleaned, true
}
