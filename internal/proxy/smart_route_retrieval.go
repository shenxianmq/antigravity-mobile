package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	smartRouteMaxIndexedConvsPool   = 250 // Expanded healthy pool (replacing legacy 20-conv hard cutoff)
	smartRouteShortlistMaxConvs     = 26  // Compact, high-density hybrid shortlist sent to LLM
	smartRouteShortlistGlobalRecent = 8   // Guaranteed globally newest conversations (implicit follow-ups)
	smartRouteShortlistPerWorkspace = 1   // Guaranteed recent conversation per active workspace
	smartRouteShortlistLexicalTopK  = 10  // Top BM25/IDF lexical matches across entire pool
	smartRouteMaxRichDocBytes       = 8192
	smartRouteMaxRichDocRunes       = 240
	smartRouteMaxManifestBytes      = 4096
	smartRouteRichProbeTimeout      = 500 * time.Millisecond // per-workspace rich profile budget
	smartRouteRichProbeConcurrency  = 4
	smartRouteMaxConvCtxCache       = 512
	smartRouteConvCtxHeadBytes      = 16 * 1024
	smartRouteConvCtxTailBytes      = 48 * 1024
	smartRouteMaxPriorTurnHints     = 2
	smartRouteMaxPriorTurnRunes     = 110
	smartRouteAutoConfThreshold     = 0.85
	smartRouteAutoMarginThreshold   = 0.18
	smartRouteAutoContinueConf      = 0.90
	smartRouteAutoContinueMargin    = 0.22
)

var (
	reSmartRouteUserReqTag  = regexp.MustCompile(`(?s)<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>`)
	reSmartRouteMetaTag     = regexp.MustCompile(`(?s)<(?:ADDITIONAL_METADATA|SYSTEM_MESSAGE|EPHEMERAL_MESSAGE)[^>]*>.*?</(?:ADDITIONAL_METADATA|SYSTEM_MESSAGE|EPHEMERAL_MESSAGE)>`)
	reSmartRouteLeadingTag  = regexp.MustCompile(`(?s)^<[^>]+>\s*`)
	reSmartRoutePathSegment = regexp.MustCompile(`(?:~|\.{1,2})?(?:/[A-Za-z0-9._\-\x{4e00}-\x{9fff}]+){2,}`)
	reSmartRouteGodotName   = regexp.MustCompile(`(?m)^config/name="([^"\n]{1,120})"`)
	reSmartRouteGodotDesc   = regexp.MustCompile(`(?m)^config/description="([^"\n]{1,200})"`)
	reSmartRouteTOMLName    = regexp.MustCompile(`(?m)^\s*name\s*=\s*["']([^"'\n]{1,120})["']`)
	reSmartRouteTOMLDesc    = regexp.MustCompile(`(?m)^\s*description\s*=\s*["']([^"'\n]{1,200})["']`)
	reSmartRouteYAMLName    = regexp.MustCompile(`(?m)^name:\s*["']?([^"'\n#]{1,100})["']?`)
	reSmartRouteYAMLDesc    = regexp.MustCompile(`(?m)^description:\s*["']?([^"'\n#]{1,200})["']?`)
	reSmartRouteComposeSvc  = regexp.MustCompile(`(?m)^  ([A-Za-z0-9][A-Za-z0-9._-]{1,48}):\s*(?:#.*)?$`)
)

// Bilingual generic stopword set (English + Chinese bigrams & common function words) so
// deterministic scoring and Stage-1 hybrid recall never get polluted by conversational filler.
var smartRouteStopwords = map[string]bool{
	// English stopwords & generic coding prompt glue
	"the": true, "and": true, "for": true, "with": true, "from": true, "into": true,
	"that": true, "this": true, "these": true, "those": true, "have": true, "has": true,
	"had": true, "are": true, "was": true, "were": true, "been": true, "being": true,
	"will": true, "would": true, "could": true, "should": true, "can": true, "may": true,
	"not": true, "but": true, "all": true, "any": true, "some": true, "more": true,
	"most": true, "other": true, "about": true, "after": true, "before": true, "when": true,
	"where": true, "what": true, "which": true, "how": true, "why": true, "who": true,
	"you": true, "your": true, "our": true, "we": true, "they": true, "their": true,
	"please": true, "help": true, "check": true, "look": true, "make": true, "need": true,
	"want": true, "just": true, "only": true, "also": true, "then": true, "than": true,
	"here": true, "there": true, "now": true, "new": true, "use": true, "using": true,
	"used": true, "file": true, "files": true, "code": true, "project": true, "repo": true,
	"issue": true, "problem": true, "error": true, "fix": true, "update": true, "add": true,
	"change": true, "work": true, "users": true, "home": true, "readme": true, "md": true,
	"http": true, "https": true, "www": true, "com": true, "true": true, "false": true,
	// Chinese high-frequency function bigrams & prompt glue
	"一下": true, "一个": true, "一些": true, "一起": true, "一样": true, "一直": true,
	"帮我": true, "帮你": true, "帮忙": true, "看看": true, "看下": true, "看一": true, "一下看": true,
	"这个": true, "那个": true, "这些": true, "那些": true, "这里": true, "那里": true,
	"什么": true, "怎么": true, "怎样": true, "如何": true, "为什": true, "什么样": true, "为什么": true,
	"可以": true, "不能": true, "能否": true, "是否": true, "没有": true, "有的": true,
	"现在": true, "目前": true, "当前": true, "刚才": true, "之前": true, "之后": true, "然后": true,
	"正常": true, "异常": true,
	"但是": true, "不过": true, "而且": true, "并且": true, "或者": true, "还是": true,
	"如果": true, "因为": true, "所以": true, "虽然": true, "已经": true, "正在": true,
	"就是": true, "不是": true, "还是说": true, "应该": true, "需要": true, "想要": true,
	"觉得": true, "感觉": true, "好像": true, "可能": true, "应该可": true, "比较": true,
	"我们": true, "你们": true, "他们": true, "自己": true, "大家": true, "其他": true,
	"问题": true, "情况": true, "地方": true, "东西": true, "内容": true, "部分": true,
	"方式": true, "方案": true, "功能": true, "系统": true, "项目": true, "工作": true,
	"修改": true, "优化": true, "检查": true, "排查": true, "确认": true, "处理": true,
	"支持": true, "使用": true, "进行": true, "实现": true, "完成": true, "开始": true,
	"以及": true, "关于": true, "对于": true, "通过": true, "根据": true, "按照": true,
	"所有": true, "全部": true, "直接": true, "自动": true, "手动": true, "默认": true,
	"一下吧": true, "的话": true, "时候": true, "里面": true, "上面": true, "下面": true,
	"怎么回": true, "回事": true, "一点": true, "很多": true, "非常": true, "特别": true,
	"比如": true, "例如": true, "就是说": true, "另外": true, "同时": true, "还有": true,
}

// Generic tech/service names that must NEVER become direct workspace name aliases
// (otherwise any prompt mentioning "web", "api", "app", "store", etc. falsely triggers direct name hit).
var smartRouteGenericAliasBlocklist = map[string]bool{
	"web": true, "app": true, "api": true, "server": true, "client": true,
	"backend": true, "frontend": true, "worker": true, "proxy": true, "db": true,
	"database": true, "redis": true, "nginx": true, "postgres": true, "postgresql": true,
	"mysql": true, "mongo": true, "mongodb": true, "caddy": true, "traefik": true,
	"site": true, "docs": true, "admin": true, "bot": true, "cli": true,
	"core": true, "service": true, "services": true, "gateway": true, "hub": true,
	"store": true, "ui": true, "ios": true, "android": true, "desktop": true,
	"mobile": true, "demo": true, "test": true, "tests": true, "main": true,
	"common": true, "shared": true, "tools": true, "scripts": true, "src": true,
	"home": true, "work": true, "dev": true, "prod": true, "staging": true,
	"dashboard": true, "portal": true, "panel": true, "console": true, "manager": true,
	"sync": true, "relay": true, "node": true, "agent": true, "plugin": true,
}

func isSmartRouteNewTaskSpecPrompt(prompt string) bool {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" {
		return false
	}
	low := strings.ToLower(trimmed)
	for _, prefix := range []string{
		"# ", "## ", "/boost", "/plan", "/grill-me", "/teamwork",
		"一个新的", "一个新得", "新建一个", "新开一个", "开一个新", "创建一个新",
		"start a new", "create a new", "new task:",
	} {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	if utf8.RuneCountInString(trimmed) >= 240 && (strings.Contains(trimmed, "\n## ") || strings.Contains(trimmed, "\n# ")) {
		return true
	}
	return false
}

func hasSmartRouteAnaphoricCue(prompt string) bool {
	low := strings.ToLower(strings.TrimSpace(prompt))
	for _, cue := range []string{
		"刚才", "刚刚", "上面", "前面", "继续", "按你", "按方案", "按这个", "还是不行",
		"没生效", "没解决", "另外", "顺便", "再看", "再查", "那把", "那就", "帮我把刚才",
		"follow up", "as you said", "still not", "earlier", "above", "previous",
	} {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}

type smartRouteConvCtxCacheEntry struct {
	turns     []string
	size      int64
	modTimeNs int64
	checkedAt time.Time
}

type smartRouteRichProfileCacheEntry struct {
	docSummary string
	stackHint  string
	dirHint    string
	aliases    []string
	sig        string
	checkedAt  time.Time
}

func normalizeCompactAlias(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func extractSmartRouteFilteredTokens(text string) map[string]int {
	lower := strings.ToLower(text)
	out := make(map[string]int)

	addTok := func(tok string) {
		tok = strings.Trim(tok, "._-/+")
		if len(tok) < 2 || smartRouteStopwords[tok] {
			return
		}
		out[tok]++
	}

	for _, tok := range reSmartRouteASCIIToken.FindAllString(lower, -1) {
		addTok(tok)
		parts := strings.FieldsFunc(tok, func(r rune) bool {
			return r == '-' || r == '_' || r == '.' || r == '/' || r == '+'
		})
		if len(parts) > 1 {
			for _, part := range parts {
				addTok(part)
			}
			// Also add compact joined form (e.g. "mygo-music" -> "mygomusic", "clean-room" -> "cleanroom")
			joined := strings.Join(parts, "")
			if len(joined) >= 4 && len(joined) <= 40 {
				addTok(joined)
			}
		}
	}

	// Adjacent ASCII word compact bigrams so spaced names ("My Go Music") match compact aliases ("mygomusic")
	asciiWords := reSmartRouteASCIIToken.FindAllString(lower, -1)
	for i := 0; i+1 < len(asciiWords); i++ {
		if len(asciiWords[i]) >= 2 && len(asciiWords[i+1]) >= 2 && !smartRouteStopwords[asciiWords[i]] && !smartRouteStopwords[asciiWords[i+1]] {
			combo := asciiWords[i] + asciiWords[i+1]
			if len(combo) >= 4 && len(combo) <= 32 {
				out[combo]++
			}
		}
	}

	// Extract CJK bigrams and 3-grams with grammatical-particle boundary splitting
	// and greedy stopword consumption so cross-word filler bigrams (e.g. "们这", "个系", "何实")
	// never leak as high-IDF false matches.
	emitCJKSegment := func(seg []rune) {
		n := len(seg)
		if n >= 2 {
			for i := 0; i+1 < n; i++ {
				bg := string(seg[i : i+2])
				if !smartRouteStopwords[bg] {
					out[bg]++
				}
			}
		}
		if n >= 3 && n <= 24 {
			for i := 0; i+2 < n; i++ {
				tg := string(seg[i : i+3])
				if !smartRouteStopwords[tg] {
					out[tg]++
				}
			}
		}
	}
	var cjkRunes []rune
	flushCJK := func() {
		n := len(cjkRunes)
		if n >= 2 {
			var cur []rune
			for i := 0; i < n; {
				if i+3 <= n && smartRouteStopwords[string(cjkRunes[i:i+3])] {
					if len(cur) >= 2 {
						emitCJKSegment(cur)
					}
					cur = cur[:0]
					i += 3
					continue
				}
				if i+2 <= n && smartRouteStopwords[string(cjkRunes[i:i+2])] {
					if len(cur) >= 2 {
						emitCJKSegment(cur)
					}
					cur = cur[:0]
					i += 2
					continue
				}
				cur = append(cur, cjkRunes[i])
				i++
			}
			if len(cur) >= 2 {
				emitCJKSegment(cur)
			}
		}
		cjkRunes = cjkRunes[:0]
	}
	for _, r := range lower {
		if smartRouteCJKBoundaryChar(r) {
			flushCJK()
			continue
		}
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			cjkRunes = append(cjkRunes, r)
		} else {
			flushCJK()
		}
	}
	flushCJK()
	return out
}

func smartRouteCJKBoundaryChar(r rune) bool {
	switch r {
	case '的', '了', '吗', '呢', '吧', '啊', '嘛', '哦', '呀', '哇', '么',
		'我', '你', '他', '她', '它', '们', '这', '那', '个',
		'把', '被', '给', '就', '都', '也', '很', '太':
		return true
	}
	return false
}

func readSafeRegularFileBounded(fp string, maxBytes int64) ([]byte, os.FileInfo, bool) {
	fi, err := os.Lstat(fp)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, nil, false
	}
	f, err := os.Open(fp)
	if err != nil {
		return nil, nil, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil || len(raw) == 0 || !utf8.Valid(raw) {
		return nil, nil, false
	}
	return raw, fi, true
}

func cleanMarkdownSnippetRichForSmartRoute(raw string, maxLines int, maxRunes int) string {
	s := reSmartRouteFence.ReplaceAllString(raw, " ")
	s = reSmartRouteHTML.ReplaceAllString(s, " ")
	s = reSmartRouteMDImgLink.ReplaceAllString(s, "$1")
	lines := strings.Split(s, "\n")
	var kept []string
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		t = strings.TrimLeft(t, "#>-*` \t")
		t = strings.TrimSpace(t)
		if t == "" || strings.HasPrefix(t, "[![") || strings.HasPrefix(t, "---") || strings.HasPrefix(t, "===") {
			continue
		}
		kept = append(kept, t)
		if len(kept) >= maxLines {
			break
		}
	}
	joined := reSmartRouteSpace.ReplaceAllString(strings.Join(kept, " · "), " ")
	return truncateSmartRouteRunes(redactSensitiveForAI(joined), maxRunes)
}

type smartRouteRichProfile struct {
	docSummary, stackHint, dirHint string
	aliases                        []string
}

// smartRouteRichProbe is one in-flight rich profile read, shared by every waiter on the same directory.
type smartRouteRichProbe struct {
	done chan struct{}
	res  smartRouteRichProfile
}

// readWorkspaceRichProfiles reads rich profiles for dirs with bounded concurrency and a short
// per-directory timeout. A directory that times out (TCC-protected ~/Downloads, stale mounts that
// block in the kernel) or a cancelled ctx yields an empty profile for that entry only. Reads of the
// same directory are de-duplicated while in flight, so a hung path holds at most one goroutine.
func (p *Proxy) readWorkspaceRichProfiles(ctx context.Context, dirs []string) []smartRouteRichProfile {
	if len(dirs) == 0 {
		return nil
	}
	out := make([]smartRouteRichProfile, len(dirs))
	p.smartRoute.mu.RLock()
	timeout := p.smartRoute.richTimeout
	p.smartRoute.mu.RUnlock()
	if timeout <= 0 {
		timeout = smartRouteRichProbeTimeout
	}

	sem := make(chan struct{}, smartRouteRichProbeConcurrency)
	var wg sync.WaitGroup
	for i, dir := range dirs {
		wg.Add(1)
		go func(i int, dir string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			probe := p.startRichProfileProbe(dir)
			timer := time.NewTimer(timeout)
			defer timer.Stop()
			select {
			case <-probe.done:
				out[i] = probe.res
				out[i].aliases = append([]string(nil), probe.res.aliases...)
			case <-timer.C:
				hint := safeTailPathHint(dir)
				if hint == "" {
					hint = filepath.Base(dir)
				}
				slog.Warn(fmt.Sprintf("[SmartRoute] rich profile probe exceeded %v, skipping: %s", timeout, hint))
			case <-ctx.Done():
			}
		}(i, dir)
	}
	wg.Wait()
	return out
}

func (p *Proxy) startRichProfileProbe(dir string) *smartRouteRichProbe {
	key := filepath.Clean(strings.TrimSpace(dir))
	p.smartRoute.mu.Lock()
	if probe, ok := p.smartRoute.richInflight[key]; ok {
		p.smartRoute.mu.Unlock()
		return probe
	}
	if p.smartRoute.richInflight == nil {
		p.smartRoute.richInflight = make(map[string]*smartRouteRichProbe)
	}
	probe := &smartRouteRichProbe{done: make(chan struct{})}
	p.smartRoute.richInflight[key] = probe
	read := p.smartRoute.richProfileHook
	p.smartRoute.mu.Unlock()
	if read == nil {
		read = p.readSafeWorkspaceRichProfile
	}

	// The deferred cleanup runs before safeGo's recover, so a panicking read still
	// releases waiters and lets the next request re-probe this path.
	safeGo("smartRoute.richProfileProbe", func() {
		defer func() {
			p.smartRoute.mu.Lock()
			delete(p.smartRoute.richInflight, key)
			p.smartRoute.mu.Unlock()
			close(probe.done)
		}()
		var res smartRouteRichProfile
		res.docSummary, res.stackHint, res.dirHint, res.aliases = read(key)
		probe.res = res
	})
	return probe
}

// readSafeWorkspaceRichProfile extracts non-secret workspace identity signals:
// - Root docs (README.md, README.zh-CN.md, AGENTS.md, CLAUDE.md) up to 460 runes
// - Safe manifest metadata (go.mod, package.json name/desc/frameworks, Package.swift, project.godot, pubspec.yaml, Cargo.toml, pyproject.toml, docker-compose service names)
// - Top-level visible directory names (excluding dotfiles)
// Strictly enforces os.Lstat regular non-symlink files, never reads .env/secrets/credentials.
func (p *Proxy) readSafeWorkspaceRichProfile(dirPath string) (docSummary, stackHint, dirHint string, aliases []string) {
	cleanDir := filepath.Clean(strings.TrimSpace(dirPath))
	if cleanDir == "" || !filepath.IsAbs(cleanDir) {
		return "", "", "", nil
	}
	now := p.smartRouteNow()

	p.smartRoute.mu.RLock()
	if cached, ok := p.smartRoute.richCache[cleanDir]; ok && now.Sub(cached.checkedAt) < smartRouteDocCacheTTL {
		p.smartRoute.mu.RUnlock()
		return cached.docSummary, cached.stackHint, cached.dirHint, append([]string(nil), cached.aliases...)
	}
	p.smartRoute.mu.RUnlock()

	dirInfo, err := os.Stat(cleanDir)
	if err != nil || !dirInfo.IsDir() {
		return "", "", "", nil
	}

	safeDocs := []string{"README.md", "README.zh-CN.md", "AGENTS.md", "CLAUDE.md"}
	safeManifests := []string{
		"go.mod", "package.json", "Package.swift", "project.godot",
		"pubspec.yaml", "Cargo.toml", "pyproject.toml",
		"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml",
	}

	var sigParts []string
	var docPaths []string
	for _, name := range safeDocs {
		fp := filepath.Join(cleanDir, name)
		fi, lerr := os.Lstat(fp)
		if lerr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			continue
		}
		sigParts = append(sigParts, fmt.Sprintf("d:%s:%d:%d", name, fi.Size(), fi.ModTime().UnixNano()))
		docPaths = append(docPaths, fp)
	}
	manifestPresent := make(map[string]string)
	for _, name := range safeManifests {
		fp := filepath.Join(cleanDir, name)
		fi, lerr := os.Lstat(fp)
		if lerr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			continue
		}
		sigParts = append(sigParts, fmt.Sprintf("m:%s:%d:%d", name, fi.Size(), fi.ModTime().UnixNano()))
		manifestPresent[name] = fp
	}
	sigParts = append(sigParts, fmt.Sprintf("dir:%d", dirInfo.ModTime().UnixNano()))
	sig := strings.Join(sigParts, "|")

	p.smartRoute.mu.RLock()
	if cached, ok := p.smartRoute.richCache[cleanDir]; ok && cached.sig == sig && sig != "" {
		p.smartRoute.mu.RUnlock()
		p.smartRoute.mu.Lock()
		if cur, exists := p.smartRoute.richCache[cleanDir]; exists && cur.sig == sig {
			cur.checkedAt = now
			p.smartRoute.richCache[cleanDir] = cur
		}
		p.smartRoute.mu.Unlock()
		return cached.docSummary, cached.stackHint, cached.dirHint, append([]string(nil), cached.aliases...)
	}
	p.smartRoute.mu.RUnlock()

	// 1. Safe root docs
	var docSnippets []string
	for _, fp := range docPaths {
		raw, _, ok := readSafeRegularFileBounded(fp, smartRouteMaxRichDocBytes)
		if !ok {
			continue
		}
		cleaned := cleanMarkdownSnippetRichForSmartRoute(string(raw), 16, 260)
		if cleaned != "" {
			docSnippets = append(docSnippets, cleaned)
		}
		if len(docSnippets) >= 2 {
			break
		}
	}
	docSummary = truncateSmartRouteRunes(strings.Join(docSnippets, " | "), smartRouteMaxRichDocRunes)

	// 2. Safe top-level directory names & Xcode/Gradle presence (zero file reads)
	var topDirs []string
	var stackTags []string
	seenStack := map[string]bool{}
	addStack := func(tag string) {
		t := strings.TrimSpace(redactSensitiveForAI(tag))
		if t == "" {
			return
		}
		k := strings.ToLower(t)
		if seenStack[k] {
			return
		}
		seenStack[k] = true
		stackTags = append(stackTags, t)
	}
	seenAlias := map[string]bool{}
	addAlias := func(a string) {
		a = strings.TrimSpace(redactSensitiveForAI(a))
		if utf8.RuneCountInString(a) < 3 || utf8.RuneCountInString(a) > 60 {
			return
		}
		k := strings.ToLower(a)
		if seenAlias[k] || smartRouteStopwords[k] || smartRouteGenericAliasBlocklist[k] {
			return
		}
		seenAlias[k] = true
		aliases = append(aliases, a)
	}

	if entries, rerr := os.ReadDir(cleanDir); rerr == nil {
		for _, e := range entries {
			nm := e.Name()
			if strings.HasPrefix(nm, ".") {
				continue
			}
			low := strings.ToLower(nm)
			if strings.HasSuffix(low, ".xcodeproj") || strings.HasSuffix(low, ".xcworkspace") {
				addStack("iOS/Xcode")
				addAlias(strings.TrimSuffix(strings.TrimSuffix(nm, ".xcodeproj"), ".xcworkspace"))
				continue
			}
			if e.IsDir() {
				if low == "node_modules" || low == "vendor" || low == "dist" || low == "build" || low == "target" || low == "bin" || low == "__pycache__" || low == "exports" {
					continue
				}
				if len(topDirs) < 12 {
					topDirs = append(topDirs, nm)
				}
				switch low {
				case "ios":
					addStack("iOS/Swift")
				case "android":
					addStack("Android/Kotlin")
				case "web":
					addStack("Web")
				}
			}
		}
	}
	if len(topDirs) > 0 {
		dirHint = truncateSmartRouteRunes(redactSensitiveForAI(strings.Join(topDirs, ", ")), 140)
	}

	// 3. Safe manifest extraction (strictly non-secret name/description/framework/service keys)
	if fp, ok := manifestPresent["go.mod"]; ok {
		if raw, _, rok := readSafeRegularFileBounded(fp, smartRouteMaxManifestBytes); rok {
			addStack("Go")
			for _, ln := range strings.Split(string(raw), "\n") {
				ln = strings.TrimSpace(ln)
				if strings.HasPrefix(ln, "module ") {
					modName := strings.TrimSpace(strings.TrimPrefix(ln, "module "))
					if modName != "" {
						addStack("module:" + modName)
						addAlias(filepath.Base(modName))
					}
					break
				}
			}
		}
	}
	if fp, ok := manifestPresent["package.json"]; ok {
		if raw, _, rok := readSafeRegularFileBounded(fp, smartRouteMaxManifestBytes); rok {
			var pkg struct {
				Name         string                 `json:"name"`
				Description  string                 `json:"description"`
				Dependencies map[string]interface{} `json:"dependencies"`
			}
			if json.Unmarshal(raw, &pkg) == nil {
				addStack("Node/JS")
				if pkg.Name != "" {
					addAlias(pkg.Name)
				}
				if pkg.Description != "" && docSummary == "" {
					docSummary = truncateSmartRouteRunes(redactSensitiveForAI(pkg.Description), 200)
				} else if pkg.Description != "" {
					addStack(truncateSmartRouteRunes(pkg.Description, 90))
				}
				for dep := range pkg.Dependencies {
					dl := strings.ToLower(dep)
					for _, fw := range []string{"next", "react", "vue", "svelte", "nuxt", "vite", "electron", "express", "fastify", "hono", "tailwindcss", "prisma", "drizzle-orm", "playwright"} {
						if dl == fw {
							addStack(fw)
						}
					}
				}
			}
		}
	}
	if fp, ok := manifestPresent["project.godot"]; ok {
		if raw, _, rok := readSafeRegularFileBounded(fp, smartRouteMaxManifestBytes); rok {
			addStack("Godot Game")
			s := string(raw)
			if m := reSmartRouteGodotName.FindStringSubmatch(s); len(m) == 2 {
				addAlias(m[1])
				addStack(m[1])
			}
			if m := reSmartRouteGodotDesc.FindStringSubmatch(s); len(m) == 2 {
				addStack(truncateSmartRouteRunes(m[1], 80))
			}
		}
	}
	if fp, ok := manifestPresent["pubspec.yaml"]; ok {
		if raw, _, rok := readSafeRegularFileBounded(fp, smartRouteMaxManifestBytes); rok {
			addStack("Flutter/Dart")
			s := string(raw)
			if m := reSmartRouteYAMLName.FindStringSubmatch(s); len(m) == 2 {
				addAlias(strings.TrimSpace(m[1]))
			}
			if m := reSmartRouteYAMLDesc.FindStringSubmatch(s); len(m) == 2 {
				addStack(truncateSmartRouteRunes(strings.TrimSpace(m[1]), 80))
			}
		}
	}
	for _, tomlFile := range []string{"Cargo.toml", "pyproject.toml"} {
		if fp, ok := manifestPresent[tomlFile]; ok {
			if raw, _, rok := readSafeRegularFileBounded(fp, smartRouteMaxManifestBytes); rok {
				if tomlFile == "Cargo.toml" {
					addStack("Rust")
				} else {
					addStack("Python")
				}
				s := string(raw)
				if m := reSmartRouteTOMLName.FindStringSubmatch(s); len(m) == 2 {
					addAlias(m[1])
				}
				if m := reSmartRouteTOMLDesc.FindStringSubmatch(s); len(m) == 2 {
					addStack(truncateSmartRouteRunes(m[1], 80))
				}
			}
		}
	}
	if _, ok := manifestPresent["Package.swift"]; ok {
		addStack("Swift")
	}
	for _, cf := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"} {
		if fp, ok := manifestPresent[cf]; ok {
			if raw, _, rok := readSafeRegularFileBounded(fp, smartRouteMaxManifestBytes); rok {
				addStack("Docker Compose")
				s := string(raw)
				if idx := strings.Index(s, "services:"); idx >= 0 {
					sub := s[idx:]
					matches := reSmartRouteComposeSvc.FindAllStringSubmatch(sub, 8)
					var svcs []string
					for _, m := range matches {
						if len(m) == 2 {
							svcs = append(svcs, m[1])
							addAlias(m[1])
						}
					}
					if len(svcs) > 0 {
						addStack("services:" + strings.Join(svcs, ","))
					}
				}
			}
			break
		}
	}

	if len(stackTags) > 0 {
		stackHint = truncateSmartRouteRunes(strings.Join(stackTags, " · "), 180)
	}

	p.smartRoute.mu.Lock()
	if p.smartRoute.richCache == nil {
		p.smartRoute.richCache = make(map[string]smartRouteRichProfileCacheEntry)
	}
	if len(p.smartRoute.richCache) >= smartRouteMaxDocCacheEntries {
		p.smartRoute.richCache = make(map[string]smartRouteRichProfileCacheEntry)
	}
	p.smartRoute.richCache[cleanDir] = smartRouteRichProfileCacheEntry{
		docSummary: docSummary,
		stackHint:  stackHint,
		dirHint:    dirHint,
		aliases:    append([]string(nil), aliases...),
		sig:        sig,
		checkedAt:  now,
	}
	p.smartRoute.mu.Unlock()

	return docSummary, stackHint, dirHint, aliases
}

func cleanTranscriptUserTurnForSmartRoute(raw interface{}) string {
	var text string
	switch v := raw.(type) {
	case string:
		text = v
	case []interface{}:
		var parts []string
		for _, item := range v {
			if s, ok := item.(string); ok {
				parts = append(parts, s)
			} else if m, ok := item.(map[string]interface{}); ok {
				if s, ok := m["text"].(string); ok {
					parts = append(parts, s)
				}
			}
		}
		text = strings.Join(parts, "\n")
	default:
		return ""
	}
	if m := reSmartRouteUserReqTag.FindStringSubmatch(text); len(m) == 2 {
		text = m[1]
	} else {
		text = reSmartRouteMetaTag.ReplaceAllString(text, " ")
	}
	text = reSmartRouteLeadingTag.ReplaceAllString(strings.TrimSpace(text), "")
	text = reSmartRouteSpace.ReplaceAllString(redactSensitiveForAI(text), " ")
	return truncateSmartRouteRunes(text, smartRouteMaxPriorTurnRunes)
}

// readSafeConversationRecentUserTurns loads up to the 2 most recent redacted user turns
// from local ~/.gemini/antigravity/brain/<cid>/.system_generated/logs/transcript.jsonl
// (bounded head+tail read, non-symlink check, mtime-cached).
// In point-in-time replay mode, callers MUST use convContextHook instead so disk future turns are never read.
func (p *Proxy) readSafeConversationRecentUserTurns(cid string) []string {
	cleanID := strings.TrimSpace(cid)
	if cleanID == "" || strings.ContainsAny(cleanID, `/\..`) {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	fp := filepath.Join(home, ".gemini", "antigravity", "brain", cleanID, ".system_generated", "logs", "transcript.jsonl")
	fi, lerr := os.Lstat(fp)
	if lerr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() <= 0 {
		return nil
	}

	now := p.smartRouteNow()
	p.smartRoute.mu.RLock()
	if cached, ok := p.smartRoute.convCtxCache[cleanID]; ok && cached.size == fi.Size() && cached.modTimeNs == fi.ModTime().UnixNano() {
		p.smartRoute.mu.RUnlock()
		return append([]string(nil), cached.turns...)
	}
	p.smartRoute.mu.RUnlock()

	f, oerr := os.Open(fp)
	if oerr != nil {
		return nil
	}
	defer f.Close()

	var chunks []byte
	if fi.Size() <= smartRouteConvCtxHeadBytes+smartRouteConvCtxTailBytes {
		chunks, _ = io.ReadAll(io.LimitReader(f, smartRouteConvCtxHeadBytes+smartRouteConvCtxTailBytes))
	} else {
		head := make([]byte, smartRouteConvCtxHeadBytes)
		nh, _ := io.ReadFull(f, head)
		chunks = append(chunks, head[:nh]...)
		chunks = append(chunks, '\n')
		if _, serr := f.Seek(fi.Size()-smartRouteConvCtxTailBytes, io.SeekStart); serr == nil {
			tail, _ := io.ReadAll(io.LimitReader(f, smartRouteConvCtxTailBytes))
			// Discard partial first line after seek
			if nl := bytes.IndexByte(tail, '\n'); nl >= 0 && nl+1 < len(tail) {
				tail = tail[nl+1:]
			}
			chunks = append(chunks, tail...)
		}
	}

	var turns []string
	seen := map[string]bool{}
	for _, line := range bytes.Split(chunks, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"USER_INPUT"`)) {
			continue
		}
		var obj struct {
			Type    string      `json:"type"`
			Content interface{} `json:"content"`
		}
		if json.Unmarshal(line, &obj) != nil || obj.Type != "USER_INPUT" {
			continue
		}
		cleaned := cleanTranscriptUserTurnForSmartRoute(obj.Content)
		if cleaned == "" || seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		turns = append(turns, cleaned)
	}
	if len(turns) > smartRouteMaxPriorTurnHints {
		// Keep first intent + most recent intent if >2 turns exist, otherwise last 2.
		turns = []string{turns[0], turns[len(turns)-1]}
	}

	p.smartRoute.mu.Lock()
	if p.smartRoute.convCtxCache == nil {
		p.smartRoute.convCtxCache = make(map[string]smartRouteConvCtxCacheEntry)
	}
	if len(p.smartRoute.convCtxCache) >= smartRouteMaxConvCtxCache {
		p.smartRoute.convCtxCache = make(map[string]smartRouteConvCtxCacheEntry)
	}
	p.smartRoute.convCtxCache[cleanID] = smartRouteConvCtxCacheEntry{
		turns:     append([]string(nil), turns...),
		size:      fi.Size(),
		modTimeNs: fi.ModTime().UnixNano(),
		checkedAt: now,
	}
	p.smartRoute.mu.Unlock()

	return turns
}

// annotateWorkspaceContainment marks broad parent container workspaces (e.g. a ~/work root or
// home directory containing child workspace repositories) so deepest-path specificity always wins.
func annotateWorkspaceContainment(workspaces []smartRouteWorkspaceProfile) {
	normPaths := make([]string, len(workspaces))
	for i, ws := range workspaces {
		if ws.FullPath != "" && !ws.Cloud {
			normPaths[i] = strings.TrimRight(filepath.Clean(ws.FullPath), string(filepath.Separator))
		}
	}
	for i := range workspaces {
		pi := normPaths[i]
		if pi == "" {
			continue
		}
		prefix := pi + string(filepath.Separator)
		children := 0
		for j := range workspaces {
			if i == j || normPaths[j] == "" {
				continue
			}
			if strings.HasPrefix(normPaths[j], prefix) {
				children++
			}
		}
		if children > 0 {
			workspaces[i].IsParentContainer = true
			workspaces[i].ChildCount = children
		}
	}
}

// isAncestorWorkspacePath reports whether parentPath strictly contains childPath.
func isAncestorWorkspacePath(parentPath, childPath string) bool {
	if parentPath == "" || childPath == "" {
		return false
	}
	pp := strings.TrimRight(filepath.Clean(parentPath), string(filepath.Separator))
	cp := strings.TrimRight(filepath.Clean(childPath), string(filepath.Separator))
	return pp != "" && cp != "" && pp != cp && strings.HasPrefix(cp, pp+string(filepath.Separator))
}

func formatSmartRouteRelativeAge(now, ts time.Time) string {
	if ts.IsZero() || now.IsZero() {
		return ""
	}
	d := now.Sub(ts)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// buildSmartRouteIDFTable computes smooth BM25-style inverse document frequencies across a set of token maps.
func buildSmartRouteIDFTable(docTokens []map[string]int) map[string]float64 {
	n := float64(len(docTokens))
	if n <= 0 {
		return nil
	}
	df := make(map[string]int, 256)
	for _, tm := range docTokens {
		for tok := range tm {
			df[tok]++
		}
	}
	idf := make(map[string]float64, len(df))
	nEff := math.Max(n, 10.0)
	for tok, cnt := range df {
		cntEff := float64(cnt)
		if float64(cnt) >= n {
			// Term appears in every workspace/doc -> suppress aggressively regardless of small N.
			cntEff = nEff
		}
		idf[tok] = math.Log(1.0 + (nEff-cntEff+0.5)/(cntEff+0.5))
	}
	return idf
}

func scoreBM25WeightedOverlap(queryTokens, docTokens map[string]int, idf map[string]float64, avgDocLen float64) (score float64, matchedCount int) {
	if len(queryTokens) == 0 || len(docTokens) == 0 {
		return 0, 0
	}
	docLen := 0.0
	for _, tf := range docTokens {
		docLen += float64(tf)
	}
	if avgDocLen < 1.0 {
		avgDocLen = 10.0
	}
	const k1 = 1.2
	const b = 0.65
	for tok := range queryTokens {
		tf := float64(docTokens[tok])
		if tf <= 0 {
			continue
		}
		matchedCount++
		w := idf[tok]
		if w <= 0 {
			w = 0.5
		}
		denom := tf + k1*(1.0-b+b*(docLen/avgDocLen))
		score += w * (tf * (k1 + 1.0)) / denom
	}
	return score, matchedCount
}

// extractExplicitPathMatchDepth checks whether the user prompt directly mentions a path or directory
// matching a workspace. Returns matched path length (higher = more specific deepest child repo).
func explicitWorkspacePathMatchDepth(lowerInput string, inputPathSegs []string, ws smartRouteWorkspaceProfile) int {
	best := 0
	fullClean := strings.ToLower(strings.TrimRight(filepath.Clean(ws.FullPath), "/"))
	if fullClean != "" && fullClean != "." && fullClean != "/" {
		if strings.Contains(lowerInput, fullClean) {
			best = len(fullClean) + 100
		}
		for _, seg := range inputPathSegs {
			segClean := strings.ToLower(strings.TrimRight(seg, "/"))
			if strings.HasPrefix(segClean, fullClean+"/") || segClean == fullClean {
				if v := len(fullClean) + 100; v > best {
					best = v
				}
			}
		}
	}
	tailClean := strings.ToLower(strings.TrimSpace(ws.PathHint))
	if tailClean != "" && strings.Contains(tailClean, "/") && strings.Contains(lowerInput, tailClean) {
		if v := len(tailClean) + 40; v > best {
			best = v
		}
	}
	dirClean := strings.ToLower(strings.TrimSpace(ws.DirBase))
	if !ws.IsParentContainer && utf8.RuneCountInString(dirClean) >= 3 {
		// Match "/<dirBase>" or "`<dirBase>`" or boundary-delimited directory mention
		if strings.Contains(lowerInput, "/"+dirClean) || strings.Contains(lowerInput, dirClean+"/") {
			if v := len(dirClean) + 25; v > best {
				best = v
			}
		}
	}
	return best
}

// directWorkspaceNameHit checks whether the prompt explicitly names a workspace by display name,
// alias, or directory basename (avoiding parent container false hits on path prefixes).
func directWorkspaceNameHit(lowerInput, compactInput string, ws smartRouteWorkspaceProfile) (hit bool, specificity int) {
	// Split structured display labels like "基建 · Multigravity · Win/Mac" into meaningful segments
	var nameCandidates []string
	addCand := func(raw string) {
		c := strings.TrimSpace(raw)
		if utf8.RuneCountInString(c) >= 2 {
			nameCandidates = append(nameCandidates, c)
		}
	}
	addCand(ws.DisplayName)
	addCand(ws.RawName)
	if !ws.IsParentContainer {
		addCand(ws.DirBase)
	}
	for _, a := range ws.Aliases {
		addCand(a)
	}
	for _, part := range strings.Split(ws.DisplayName, "·") {
		p := strings.TrimSpace(part)
		low := strings.ToLower(p)
		// Skip generic taxonomy prefixes/platform suffixes in structured folder labels
		if low == "" || low == "mac" || low == "nas" || low == "ios" || low == "web" || low == "win" ||
			low == "win/mac" || low == "ios/web" || low == "win/mac/ios" ||
			p == "工具" || p == "基建" || p == "应用" || p == "游戏" || p == "合作" || p == "主项目" || p == "调研" || p == "官网" {
			continue
		}
		addCand(p)
	}

	best := 0
	for _, nm := range nameCandidates {
		lowNm := strings.ToLower(nm)
		if smartRouteStopwords[lowNm] {
			continue
		}
		if utf8.RuneCountInString(lowNm) >= 2 && strings.Contains(lowerInput, lowNm) {
			// Guard short ASCII words (<=3 chars) with word boundaries so "rec" doesn't match "record"
			if len(lowNm) <= 3 && isPureASCII(lowNm) && !containsASCIIWordBoundary(lowerInput, lowNm) {
				continue
			}
			if s := utf8.RuneCountInString(lowNm) * 4; s > best {
				best = s
			}
		}
		compNm := normalizeCompactAlias(nm)
		if utf8.RuneCountInString(compNm) >= 4 && strings.Contains(compactInput, compNm) {
			if s := utf8.RuneCountInString(compNm) * 3; s > best {
				best = s
			}
		}
	}
	return best > 0, best
}

func isPureASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 128 {
			return false
		}
	}
	return true
}

func containsASCIIWordBoundary(text, word string) bool {
	idx := 0
	for {
		pos := strings.Index(text[idx:], word)
		if pos < 0 {
			return false
		}
		abs := idx + pos
		leftOK := abs == 0 || !isASCIIAlphaNum(text[abs-1])
		rightPos := abs + len(word)
		rightOK := rightPos >= len(text) || !isASCIIAlphaNum(text[rightPos])
		if leftOK && rightOK {
			return true
		}
		idx = abs + 1
		if idx >= len(text) {
			return false
		}
	}
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// selectHybridShortlistConversations performs Stage-1 wide hybrid retrieval over the expanded
// conversation pool (up to 250 healthy sessions) and returns a dense, high-recall shortlist
// (<=36 conversations) combining:
//  1. Global recency top-N (catches immediate implicit follow-ups)
//  2. Per-workspace recency floor (prevents noisy workspaces from starving others)
//  3. BM25/IDF lexical relevance top-K over title + summary + prior user turns + workspace name
func selectHybridShortlistConversations(
	cleanPrompt string,
	cleanAttachments []string,
	snap *smartRouteIndexSnapshot,
) []smartRouteConvProfile {
	out, _ := selectHybridShortlistConversationsDetailed(cleanPrompt, cleanAttachments, snap)
	return out
}

func selectHybridShortlistConversationsDetailed(
	cleanPrompt string,
	cleanAttachments []string,
	snap *smartRouteIndexSnapshot,
) ([]smartRouteConvProfile, []SmartRouteShortlistItem) {
	if snap == nil || len(snap.Conversations) == 0 {
		return nil, nil
	}
	if len(snap.Conversations) <= smartRouteShortlistMaxConvs {
		out := append([]smartRouteConvProfile(nil), snap.Conversations...)
		meta := make([]SmartRouteShortlistItem, 0, len(out))
		for _, c := range out {
			meta = append(meta, SmartRouteShortlistItem{
				CascadeID:     c.CascadeID,
				Title:         truncateSmartRouteRunes(c.Title, 80),
				WorkspaceName: c.WorkspaceName,
				Age:           c.RelativeAge,
				Source:        "all",
			})
		}
		return out, meta
	}

	combinedInput := strings.TrimSpace(cleanPrompt + " " + strings.Join(cleanAttachments, " "))
	queryTokens := extractSmartRouteFilteredTokens(combinedInput)

	convTokenMaps := make([]map[string]int, len(snap.Conversations))
	totalLen := 0.0
	for i, c := range snap.Conversations {
		corpus := c.Title + " " + c.Summary + " " + c.WorkspaceName + " " + strings.Join(c.PriorUserTurns, " ")
		tm := extractSmartRouteFilteredTokens(corpus)
		convTokenMaps[i] = tm
		for _, tf := range tm {
			totalLen += float64(tf)
		}
	}
	avgLen := totalLen / math.Max(1.0, float64(len(snap.Conversations)))
	idf := buildSmartRouteIDFTable(convTokenMaps)

	type scoredIdx struct {
		idx   int
		score float64
	}
	var lexical []scoredIdx
	for i := range snap.Conversations {
		sc, hits := scoreBM25WeightedOverlap(queryTokens, convTokenMaps[i], idf, avgLen)
		if hits > 0 && sc > 0.4 {
			lexical = append(lexical, scoredIdx{idx: i, score: sc})
		}
	}
	sort.Slice(lexical, func(i, j int) bool {
		if lexical[i].score != lexical[j].score {
			return lexical[i].score > lexical[j].score
		}
		return lexical[i].idx < lexical[j].idx
	})

	selected := make(map[int]bool, smartRouteShortlistMaxConvs)
	sourceByCID := make(map[string]string, smartRouteShortlistMaxConvs)
	var out []smartRouteConvProfile
	addIdx := func(i int, source string) {
		if i < 0 || i >= len(snap.Conversations) || selected[i] || len(out) >= smartRouteShortlistMaxConvs {
			return
		}
		selected[i] = true
		c := snap.Conversations[i]
		sourceByCID[c.CascadeID] = source
		out = append(out, c)
	}

	// Channel 1: Global newest conversations (implicit immediate follow-ups)
	for i := 0; i < len(snap.Conversations) && i < smartRouteShortlistGlobalRecent; i++ {
		addIdx(i, "recent")
	}

	// Channel 2: Top BM25/IDF lexical hits across the entire 250-conv pool (rescues rank-70+ topic continuations!)
	for i := 0; i < len(lexical) && i < smartRouteShortlistLexicalTopK; i++ {
		addIdx(lexical[i].idx, "lexical")
	}

	// Channel 3: Per-workspace recency floor (guarantees coverage across every active workspace)
	wsPicked := make(map[string]int)
	for pass := 1; pass <= smartRouteShortlistPerWorkspace && len(out) < smartRouteShortlistMaxConvs; pass++ {
		for i, c := range snap.Conversations {
			if len(out) >= smartRouteShortlistMaxConvs {
				break
			}
			wsKey := c.ProjectID
			if c.IsStandalone || wsKey == "" {
				wsKey = SmartRouteStandaloneProjectID
			}
			if wsPicked[wsKey] < pass {
				wsPicked[wsKey]++
				addIdx(i, "ws_floor")
			}
		}
	}

	// Keep final shortlist ordered by recency descending for clear LLM temporal perception
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastModified.Equal(out[j].LastModified) {
			return out[i].LastModified.After(out[j].LastModified)
		}
		return out[i].CascadeID < out[j].CascadeID
	})
	meta := make([]SmartRouteShortlistItem, 0, len(out))
	for _, c := range out {
		meta = append(meta, SmartRouteShortlistItem{
			CascadeID:     c.CascadeID,
			Title:         truncateSmartRouteRunes(c.Title, 80),
			WorkspaceName: c.WorkspaceName,
			Age:           c.RelativeAge,
			Source:        sourceByCID[c.CascadeID],
		})
	}
	return out, meta
}

// countExplicitWorkspaceMentions counts how many distinct non-container workspaces are explicitly
// named or path-referenced in the user prompt (used for multi-repo disambiguation gating).
func findExplicitlyMentionedWorkspaces(cleanPrompt string, cleanAttachments []string, snap *smartRouteIndexSnapshot) []*smartRouteWorkspaceProfile {
	if snap == nil {
		return nil
	}
	combined := strings.TrimSpace(cleanPrompt + " " + strings.Join(cleanAttachments, " "))
	lowerInput := strings.ToLower(combined)
	compactInput := normalizeCompactAlias(combined)
	pathSegs := reSmartRoutePathSegment.FindAllString(combined, -1)

	var hits []*smartRouteWorkspaceProfile
	for i := range snap.Workspaces {
		ws := &snap.Workspaces[i]
		if ws.IsParentContainer {
			continue
		}
		pDepth := explicitWorkspacePathMatchDepth(lowerInput, pathSegs, *ws)
		nameHit, _ := directWorkspaceNameHit(lowerInput, compactInput, *ws)
		if pDepth > 0 || nameHit {
			hits = append(hits, ws)
		}
	}
	return hits
}

// scoreSmartRouteDeterministicV2 provides stopword-filtered BM25/IDF scoring with longest-path
// specificity arbitration (preventing parent directory ties) and rich prior-turn continuation scoring.
func scoreSmartRouteDeterministicV2(cleanPrompt string, cleanAttachments []string, snap *smartRouteIndexSnapshot, lang string, now time.Time) []SmartRouteCandidate {
	combinedInput := strings.TrimSpace(cleanPrompt + " " + strings.Join(cleanAttachments, " "))
	lowerInput := strings.ToLower(combinedInput)
	compactInput := normalizeCompactAlias(combinedInput)
	inputTokens := extractSmartRouteFilteredTokens(combinedInput)
	inputPathSegs := reSmartRoutePathSegment.FindAllString(combinedInput, -1)
	standaloneLabel := smartRouteStandaloneName(lang)

	// Precompute workspace corpora & cross-workspace IDF
	wsTokenMaps := make([]map[string]int, len(snap.Workspaces))
	wsPathDepths := make([]int, len(snap.Workspaces))
	wsNameHits := make([]int, len(snap.Workspaces))
	totalWsLen := 0.0
	for i, ws := range snap.Workspaces {
		corpus := strings.Join([]string{
			ws.DisplayName, ws.RawName, ws.DirBase, ws.PathHint,
			ws.DocSummary, ws.StackHint, ws.DirHint,
			strings.Join(ws.Aliases, " "),
			strings.Join(ws.RecentTopics, " "),
		}, " ")
		tm := extractSmartRouteFilteredTokens(corpus)
		wsTokenMaps[i] = tm
		for _, tf := range tm {
			totalWsLen += float64(tf)
		}
		wsPathDepths[i] = explicitWorkspacePathMatchDepth(lowerInput, inputPathSegs, ws)
		if hit, spec := directWorkspaceNameHit(lowerInput, compactInput, ws); hit {
			wsNameHits[i] = spec
		}
	}
	avgWsLen := totalWsLen / math.Max(1.0, float64(len(snap.Workspaces)))
	wsIDF := buildSmartRouteIDFTable(wsTokenMaps)

	// Identify any matched child workspaces so ancestor container workspaces are suppressed.
	suppressedAncestors := make(map[int]bool)
	for i, wsChild := range snap.Workspaces {
		if wsPathDepths[i] == 0 && wsNameHits[i] == 0 {
			continue
		}
		for j, wsParent := range snap.Workspaces {
			if i == j {
				continue
			}
			if isAncestorWorkspacePath(wsParent.FullPath, wsChild.FullPath) {
				suppressedAncestors[j] = true
			}
		}
	}

	// Track unclamped raw scores so sorting NEVER suffers from artificial clamp ties!
	type scoredEntry struct {
		raw  float64
		cand SmartRouteCandidate
	}
	var entries []scoredEntry
	maxWsRaw := 0.0
	maxConvRaw := 0.0
	anyDirectWsHit := false

	// Total query IDF mass for normalized coverage checks (prevents long noisy prompts from spamming FPs)
	queryWsIDFSum := 0.0
	for tok := range inputTokens {
		w := wsIDF[tok]
		if w <= 0 {
			w = 0.5
		}
		queryWsIDFSum += w
	}

	// 1. Score visible workspaces with path specificity + BM25/IDF (unclamped raw score)
	for idx, ws := range snap.Workspaces {
		rawScore := 0.0
		reason := ""

		pathDepth := wsPathDepths[idx]
		nameSpec := wsNameHits[idx]

		if pathDepth > 0 && !suppressedAncestors[idx] {
			// Monotonic boost by matched path length so deeper child repos strictly beat ancestors
			rawScore += 1.40 + float64(pathDepth)*0.008
			reason = smartRouteReasonWorkspaceMatch(lang, ws.DisplayName)
			anyDirectWsHit = true
		} else if nameSpec > 0 && !suppressedAncestors[idx] {
			rawScore += 0.95 + float64(nameSpec)*0.015
			reason = smartRouteReasonWorkspaceMatch(lang, ws.DisplayName)
			anyDirectWsHit = true
		}

		// Split identity tokens (display name, dir, aliases, stack) vs secondary doc/topic tokens
		// so explicit project identity outweighs incidental words inside README/AGENTS.md.
		idCorpus := strings.Join([]string{ws.DisplayName, ws.RawName, ws.DirBase, ws.PathHint, ws.StackHint, strings.Join(ws.Aliases, " ")}, " ")
		idTokens := extractSmartRouteFilteredTokens(idCorpus)
		idBM25, idHits := scoreBM25WeightedOverlap(inputTokens, idTokens, wsIDF, math.Max(6.0, avgWsLen*0.35))
		docBM25, docHits := scoreBM25WeightedOverlap(inputTokens, wsTokenMaps[idx], wsIDF, avgWsLen)

		if idHits > 0 && idBM25 > 0.35 {
			rawScore += 0.55 * (1.0 - math.Exp(-idBM25/5.0))
			if reason == "" {
				reason = smartRouteReasonWorkspaceTopic(lang, ws.DisplayName)
			}
		}
		if docHits > 0 && docBM25 > 0.6 {
			// Coverage-weighted doc match avoids false boosts from 1-2 generic bigrams
			docContrib := 0.45 * (1.0 - math.Exp(-docBM25/8.0))
			if docHits == 1 && idHits == 0 && pathDepth == 0 && nameSpec == 0 {
				docContrib *= 0.45
			}
			rawScore += docContrib
			if reason == "" {
				reason = smartRouteReasonWorkspaceTopic(lang, ws.DisplayName)
			}
		}

		if suppressedAncestors[idx] {
			rawScore *= 0.22
		} else if ws.IsParentContainer && pathDepth == 0 && nameSpec == 0 {
			rawScore *= 0.68
		}

		// Tiny recency tie-breaker only when there is already a real signal
		if rawScore >= 0.20 && idx < 5 && !ws.LastActive.IsZero() {
			rawScore += float64(5-idx) * 0.004
		}

		if rawScore >= 0.22 {
			if rawScore > maxWsRaw {
				maxWsRaw = rawScore
			}
			if reason == "" {
				reason = smartRouteReasonRecentWorkspace(lang)
			}
			// Smooth strictly monotonic mapping rawScore -> [0.15, 0.88] with zero flat-cap ties!
			conf := clampSmartRouteConfidence(0.88 * (1.0 - math.Exp(-rawScore/0.95)))
			la := ""
			if !ws.LastActive.IsZero() {
				la = ws.LastActive.UTC().Format(time.RFC3339)
			}
			entries = append(entries, scoredEntry{
				raw: rawScore,
				cand: SmartRouteCandidate{
					Action:          SmartRouteActionCreateWorkspace,
					ProjectID:       ws.ProjectID,
					WorkspaceURI:    ws.WorkspaceURI,
					WorkspaceName:   ws.DisplayName,
					WorkspacePath:   ws.FullPath,
					LastActiveTime:  la,
					Cloud:           ws.Cloud,
					Backend:         ws.Backend,
					Confidence:      conf,
					ConfidenceLevel: confidenceLevelForScore(conf),
					Reason:          reason,
				},
			})
		}
	}

	// 2. Score recent healthy conversations with strict precision gating (Title weighted 2.5x over PriorUserTurns)
	if len(snap.Conversations) > 0 && len(inputTokens) > 0 {
		titleTokenMaps := make([]map[string]int, len(snap.Conversations))
		fullTokenMaps := make([]map[string]int, len(snap.Conversations))
		totalFullLen := 0.0
		for i, c := range snap.Conversations {
			ttm := extractSmartRouteFilteredTokens(c.Title + " " + c.Summary)
			ftm := extractSmartRouteFilteredTokens(c.Title + " " + c.Summary + " " + strings.Join(c.PriorUserTurns, " "))
			titleTokenMaps[i] = ttm
			fullTokenMaps[i] = ftm
			for _, tf := range ftm {
				totalFullLen += float64(tf)
			}
		}
		avgConvLen := totalFullLen / math.Max(1.0, float64(len(snap.Conversations)))
		convIDF := buildSmartRouteIDFTable(fullTokenMaps)

		queryConvIDFSum := 0.0
		for tok := range inputTokens {
			w := convIDF[tok]
			if w <= 0 {
				w = 0.5
			}
			queryConvIDFSum += w
		}

		for i, conv := range snap.Conversations {
			titleBM25, titleHits := scoreBM25WeightedOverlap(inputTokens, titleTokenMaps[i], convIDF, 10.0)
			fullBM25, fullHits := scoreBM25WeightedOverlap(inputTokens, fullTokenMaps[i], convIDF, avgConvLen)

			matchedIDFSum := 0.0
			for tok := range inputTokens {
				if fullTokenMaps[i][tok] > 0 {
					w := convIDF[tok]
					if w <= 0 {
						w = 0.5
					}
					matchedIDFSum += w
				}
			}
			coverage := 0.0
			if queryConvIDFSum > 0 {
				coverage = matchedIDFSum / queryConvIDFSum
			}

			lowerTitle := strings.ToLower(conv.Title)
			exactSub := utf8.RuneCountInString(lowerTitle) >= 4 &&
				(strings.Contains(lowerInput, lowerTitle) || (utf8.RuneCountInString(lowerInput) >= 4 && strings.Contains(lowerTitle, lowerInput)))

			// Weighted combination: require strong title alignment OR very dense full-text match
			// so unrelated prior turns never spam false positives against standalone/new-chat queries.
			combinedBM25 := titleBM25*1.8 + fullBM25*0.65
			if !exactSub {
				if titleHits < 2 && (fullHits < 4 || fullBM25 < 12.5 || coverage < 0.38) {
					continue
				}
				if combinedBM25 < 10.5 || (coverage < 0.30 && combinedBM25 < 16.0) {
					continue
				}
			}

			ageHours := 24.0
			if !now.IsZero() && !conv.LastModified.IsZero() {
				ageHours = math.Max(0.0, now.Sub(conv.LastModified).Hours())
			}
			recencyFactor := 0.18 * math.Exp(-ageHours/12.0)
			rawScore := 0.32 + 0.72*(1.0-math.Exp(-combinedBM25/16.0)) + recencyFactor
			if exactSub {
				rawScore = math.Max(rawScore, 1.35)
			}
			if rawScore > maxConvRaw {
				maxConvRaw = rawScore
			}
			conf := clampSmartRouteConfidence(0.84 * (1.0 - math.Exp(-rawScore/0.95)))
			entries = append(entries, scoredEntry{
				raw: rawScore,
				cand: SmartRouteCandidate{
					Action:          SmartRouteActionContinue,
					ProjectID:       conv.ProjectID,
					WorkspaceURI:    conv.WorkspaceURI,
					WorkspaceName:   conv.WorkspaceName,
					WorkspacePath:   conv.WorkspacePath,
					TargetCascadeID: conv.CascadeID,
					TargetTitle:     conv.Title,
					LastActiveTime:  conv.LastModified.UTC().Format(time.RFC3339),
					Cloud:           conv.Cloud,
					Backend:         conv.Backend,
					Confidence:      conf,
					ConfidenceLevel: confidenceLevelForScore(conf),
					Reason:          smartRouteReasonContinueMatch(lang),
				},
			})
		}
	}

	// 3. Evaluate Standalone (outside-of-project) candidate based on strongest workspace/conversation evidence
	bestEvidence := math.Max(maxWsRaw, maxConvRaw)
	standaloneRaw := 0.28
	if !anyDirectWsHit && bestEvidence < 0.52 {
		standaloneRaw = 0.88
	} else if !anyDirectWsHit && bestEvidence < 0.72 {
		standaloneRaw = 0.62
	}
	standaloneConf := clampSmartRouteConfidence(0.74 * (1.0 - math.Exp(-standaloneRaw/0.85)))
	entries = append(entries, scoredEntry{
		raw: standaloneRaw,
		cand: SmartRouteCandidate{
			Action:          SmartRouteActionCreateStandalone,
			ProjectID:       SmartRouteStandaloneProjectID,
			WorkspaceURI:    "",
			WorkspaceName:   standaloneLabel,
			Confidence:      standaloneConf,
			ConfidenceLevel: confidenceLevelForScore(standaloneConf),
			Reason:          smartRouteReasonStandalone(lang),
		},
	})

	// If no workspace matched at all, include up to 2 most recently active non-container workspaces for easy manual selection
	if maxWsRaw < 0.22 && len(snap.Workspaces) > 0 {
		added := 0
		for _, ws := range snap.Workspaces {
			if ws.IsParentContainer && len(snap.Workspaces) > 2 {
				continue
			}
			la := ""
			if !ws.LastActive.IsZero() {
				la = ws.LastActive.UTC().Format(time.RFC3339)
			}
			raw := 0.26 - float64(added)*0.04
			conf := clampSmartRouteConfidence(0.34 - float64(added)*0.05)
			entries = append(entries, scoredEntry{
				raw: raw,
				cand: SmartRouteCandidate{
					Action:          SmartRouteActionCreateWorkspace,
					ProjectID:       ws.ProjectID,
					WorkspaceURI:    ws.WorkspaceURI,
					WorkspaceName:   ws.DisplayName,
					WorkspacePath:   ws.FullPath,
					LastActiveTime:  la,
					Cloud:           ws.Cloud,
					Backend:         ws.Backend,
					Confidence:      conf,
					ConfidenceLevel: confidenceLevelForScore(conf),
					Reason:          smartRouteReasonRecentWorkspace(lang),
				},
			})
			added++
			if added >= 2 {
				break
			}
		}
	}

	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].raw != entries[j].raw {
			return entries[i].raw > entries[j].raw
		}
		if entries[i].cand.Action != entries[j].cand.Action {
			return entries[i].cand.Action != SmartRouteActionCreateStandalone
		}
		return entries[i].cand.WorkspaceName < entries[j].cand.WorkspaceName
	})
	scored := make([]SmartRouteCandidate, 0, minInt(len(entries), smartRouteMaxCandidates))
	for i := 0; i < len(entries) && i < smartRouteMaxCandidates; i++ {
		c := entries[i].cand
		c.ID = fmt.Sprintf("cand_%d", i+1)
		scored = append(scored, c)
	}
	return scored
}

// calibrateSmartRouteDecision applies post-hallucination calibration and conservative
// auto-commit safety gating to keep False Auto-Commit Rate near zero.
func calibrateSmartRouteDecision(
	cleanPrompt string,
	cleanAttachments []string,
	snap *smartRouteIndexSnapshot,
	candidates []SmartRouteCandidate,
	degraded bool,
	hadHallucination bool,
	prefs SmartRoutePrefs,
) (mode string, countdownSec int, calibrated []SmartRouteCandidate) {
	mode, countdownSec, calibrated, _ = calibrateSmartRouteDecisionWithReason(
		cleanPrompt, cleanAttachments, snap, candidates, degraded, hadHallucination, prefs,
	)
	return mode, countdownSec, calibrated
}

func calibrateSmartRouteDecisionWithReason(
	cleanPrompt string,
	cleanAttachments []string,
	snap *smartRouteIndexSnapshot,
	candidates []SmartRouteCandidate,
	degraded bool,
	hadHallucination bool,
	prefs SmartRoutePrefs,
) (mode string, countdownSec int, calibrated []SmartRouteCandidate, reason string) {
	calibrated = append([]SmartRouteCandidate(nil), candidates...)

	penalized := false
	if hadHallucination && len(calibrated) > 0 {
		for i := range calibrated {
			if len(calibrated) > 1 {
				calibrated[i].Confidence = clampSmartRouteConfidence(calibrated[i].Confidence * 0.90)
				calibrated[i].ConfidenceLevel = confidenceLevelForScore(calibrated[i].Confidence)
				penalized = true
			}
		}
	}

	mode = SmartRouteModeDisambiguate10S
	countdownSec = prefs.DisambiguateCountdownSec
	if degraded {
		return mode, countdownSec, calibrated, "degraded_fallback: forced disambiguate mode"
	}
	if len(calibrated) == 0 {
		return mode, countdownSec, calibrated, "no_candidates"
	}

	top := calibrated[0]
	margin := 1.0
	if len(calibrated) > 1 {
		margin = top.Confidence - calibrated[1].Confidence
	}
	hallucSuffix := ""
	if penalized {
		hallucSuffix = " [hallucination_penalty x0.90 applied]"
	}

	mentionedWS := findExplicitlyMentionedWorkspaces(cleanPrompt, cleanAttachments, snap)
	if len(mentionedWS) >= 2 && top.Action != SmartRouteActionContinue {
		var names []string
		for _, w := range mentionedWS {
			names = append(names, w.DisplayName)
		}
		return SmartRouteModeDisambiguate10S, prefs.DisambiguateCountdownSec, calibrated,
			fmt.Sprintf("guard: multi_workspace_mention (%s) -> disambiguate%s", strings.Join(names, ", "), hallucSuffix)
	}

	nonSpaceRunes := utf8.RuneCountInString(reSmartRouteSpace.ReplaceAllString(cleanPrompt, ""))
	if nonSpaceRunes < 14 && len(cleanAttachments) == 0 && len(mentionedWS) == 0 && top.Confidence < 0.92 {
		return SmartRouteModeDisambiguate10S, prefs.DisambiguateCountdownSec, calibrated,
			fmt.Sprintf("guard: short_underspecified_prompt (%d runes < 14, top=%.2f < 0.92) -> disambiguate%s", nonSpaceRunes, top.Confidence, hallucSuffix)
	}

	reqConf := smartRouteAutoConfThreshold
	reqMargin := smartRouteAutoMarginThreshold
	if top.Action == SmartRouteActionContinue {
		if isSmartRouteNewTaskSpecPrompt(cleanPrompt) {
			return SmartRouteModeDisambiguate10S, prefs.DisambiguateCountdownSec, calibrated,
				"guard: new_task_spec_blocked_continue_auto -> disambiguate" + hallucSuffix
		}
		if snap != nil {
			if conv := snap.ConvByID[top.TargetCascadeID]; conv != nil && !conv.LastModified.IsZero() {
				ageStr := strings.ToLower(strings.TrimSpace(conv.RelativeAge))
				isVeryRecent := ageStr == "just now" || strings.HasSuffix(ageStr, "m ago")
				if !isVeryRecent && !hasSmartRouteAnaphoricCue(cleanPrompt) && len(calibrated) > 1 {
					return SmartRouteModeDisambiguate10S, prefs.DisambiguateCountdownSec, calibrated,
						fmt.Sprintf("guard: older_thread_no_anaphora (age=%s) -> disambiguate%s", ageStr, hallucSuffix)
				}
				if strings.HasSuffix(ageStr, "d ago") && !hasSmartRouteAnaphoricCue(cleanPrompt) {
					return SmartRouteModeDisambiguate10S, prefs.DisambiguateCountdownSec, calibrated,
						fmt.Sprintf("guard: multi_day_thread_no_anaphora (age=%s) -> disambiguate%s", ageStr, hallucSuffix)
				}
			}
		}
		reqConf = smartRouteAutoContinueConf
		reqMargin = smartRouteAutoContinueMargin
	}
	if top.Confidence >= reqConf && margin >= reqMargin {
		mode = SmartRouteModeAuto3S
		countdownSec = prefs.AutoCountdownSec
		reason = fmt.Sprintf("auto_threshold_met (top=%.2f>=%.2f, margin=%.2f>=%.2f) -> auto_3s (%ds)%s",
			top.Confidence, reqConf, margin, reqMargin, countdownSec, hallucSuffix)
	} else {
		reason = fmt.Sprintf("below_auto_threshold (top=%.2f/%.2f, margin=%.2f/%.2f) -> disambiguate (%ds)%s",
			top.Confidence, reqConf, margin, reqMargin, countdownSec, hallucSuffix)
	}
	return mode, countdownSec, calibrated, reason
}
