package strm

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/ambra-media/ambra/internal/pkg/netutil"
	"github.com/ambra-media/ambra/internal/plugins"
)

const (
	maxStrmFileBytes = 64 * 1024
	defaultPriority  = 10
)

var _ plugins.DefaultConfigExporter = (*Resolver)(nil)

// Resolver implements plugins.StreamResolver for .strm files with optional 302 redirect.
type Resolver struct {
	enabled   atomic.Bool
	enable302 atomic.Bool
	priority  atomic.Int64

	mu              sync.RWMutex
	allowedLoopback map[string]struct{}
}

func New(enable302 bool) *Resolver {
	r := &Resolver{}
	r.enabled.Store(true)
	r.enable302.Store(enable302)
	r.priority.Store(defaultPriority)
	return r
}

func (r *Resolver) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:          "ambra.builtin.strm",
		Name:        "STRM 302 Stream Resolver",
		Version:     "1.0.0",
		Description: "Resolves .strm files into direct HTTP/HTTPS URLs with native 302 redirect support",
		Author:      "Ambra",
		BuiltIn:     true,
		Enabled:     r.enabled.Load(),
		Priority:    int(r.priority.Load()),
		Kinds:       []plugins.Kind{plugins.KindStream},
	}
}

func (r *Resolver) DefaultConfig() map[string]any {
	return map[string]any{
		"enabled":                r.enabled.Load(),
		"enable_302":             r.enable302.Load(),
		"priority":               int(r.priority.Load()),
		"allowed_loopback_hosts": r.AllowedLoopbackHosts(),
	}
}

func (r *Resolver) Configure(cfg map[string]any) error {
	if cfg == nil {
		return nil
	}
	if v, ok := cfg["enabled"].(bool); ok {
		r.enabled.Store(v)
	} else if v, ok := cfg["Enabled"].(bool); ok {
		r.enabled.Store(v)
	}
	if v, ok := cfg["enable_302"].(bool); ok {
		r.enable302.Store(v)
	} else if v, ok := cfg["Enable302"].(bool); ok {
		r.enable302.Store(v)
	}
	for _, k := range []string{"priority", "Priority"} {
		if raw, exists := cfg[k]; exists {
			switch n := raw.(type) {
			case int:
				r.priority.Store(int64(n))
			case int64:
				r.priority.Store(n)
			case float64:
				r.priority.Store(int64(n))
			}
			break
		}
	}
	for _, k := range []string{"allowed_loopback_hosts", "AllowedLoopbackHosts"} {
		if raw, exists := cfg[k]; exists {
			parsed := parseAllowedLoopbackHosts(raw)
			r.mu.Lock()
			r.allowedLoopback = parsed
			r.mu.Unlock()
			break
		}
	}
	return nil
}

// AllowedLoopbackHosts returns a sorted copy of configured exact host:port loopback allowlist entries.
func (r *Resolver) AllowedLoopbackHosts() []string {
	if r == nil {
		return []string{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.allowedLoopback) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(r.allowedLoopback))
	for hp := range r.allowedLoopback {
		out = append(out, hp)
	}
	sort.Strings(out)
	return out
}

// IsAllowedLoopbackHost reports whether rawURL is an http/https loopback URL whose exact
// host:port matches the explicitly configured allowed_loopback_hosts allowlist.
func (r *Resolver) IsAllowedLoopbackHost(rawURL string) bool {
	if r == nil {
		return false
	}
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || !isLoopbackHostname(host) {
		return false
	}
	port := strings.TrimSpace(u.Port())
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	key := net.JoinHostPort(host, port)
	r.mu.RLock()
	_, ok := r.allowedLoopback[key]
	r.mu.RUnlock()
	return ok
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func normalizeLoopbackHostPort(entry string) (string, bool) {
	e := strings.TrimSpace(entry)
	if e == "" {
		return "", false
	}
	host, port, err := net.SplitHostPort(e)
	if err != nil {
		return "", false
	}
	host = strings.ToLower(strings.TrimSpace(host))
	port = strings.TrimSpace(port)
	if host == "" || !isLoopbackHostname(host) {
		return "", false
	}
	pNum, err := strconv.Atoi(port)
	if err != nil || pNum < 1 || pNum > 65535 {
		return "", false
	}
	return net.JoinHostPort(host, strconv.Itoa(pNum)), true
}

func parseAllowedLoopbackHosts(raw any) map[string]struct{} {
	out := make(map[string]struct{})
	addEntry := func(s string) {
		for _, tok := range strings.FieldsFunc(s, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r' || r == ';'
		}) {
			if norm, ok := normalizeLoopbackHostPort(tok); ok {
				out[norm] = struct{}{}
			}
		}
	}
	switch v := raw.(type) {
	case string:
		addEntry(v)
	case []string:
		for _, s := range v {
			addEntry(s)
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				addEntry(s)
			}
		}
	}
	return out
}

func sanitizeHeaderValue(v string) string {
	var b strings.Builder
	b.Grow(len(v))
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c < 0x20 || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String())
}

func parseKodiPipeHeaders(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	vals, err := url.ParseQuery(raw)
	if err != nil || len(vals) == 0 {
		return nil
	}
	headers := make(map[string]string)
	for k, list := range vals {
		if len(list) == 0 {
			continue
		}
		var canonical string
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "user-agent":
			canonical = "User-Agent"
		case "referer":
			canonical = "Referer"
		case "origin":
			canonical = "Origin"
		default:
			continue
		}
		if clean := sanitizeHeaderValue(list[0]); clean != "" {
			headers[canonical] = clean
		}
	}
	if len(headers) == 0 {
		return nil
	}
	return headers
}

func resolveStrmSymlinkWithinDir(strmPath string) (string, bool) {
	baseDir := filepath.Dir(filepath.Clean(strmPath))
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		realBase, err = filepath.Abs(baseDir)
		if err != nil {
			return "", false
		}
	}
	realTarget, err := filepath.EvalSymlinks(filepath.Clean(strmPath))
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(realBase, realTarget)
	if err != nil {
		return "", false
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return realTarget, true
}

func (r *Resolver) ResolveStream(_ context.Context, rawPath string) (*plugins.StreamResolveResult, error) {
	if !r.enabled.Load() {
		return nil, nil
	}
	if !strings.EqualFold(filepath.Ext(rawPath), ".strm") {
		return nil, nil
	}
	fi, err := os.Lstat(rawPath)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		return nil, fmt.Errorf("strm: path %q is a directory", rawPath)
	}
	openPath := rawPath
	if fi.Mode()&os.ModeSymlink != 0 {
		resolved, ok := resolveStrmSymlinkWithinDir(rawPath)
		if !ok {
			return nil, fmt.Errorf("strm: symlink %q escapes media directory", rawPath)
		}
		targetInfo, statErr := os.Stat(resolved)
		if statErr != nil {
			return nil, statErr
		}
		if !targetInfo.Mode().IsRegular() {
			return nil, fmt.Errorf("strm: symlink target %q is not a regular file", resolved)
		}
		openPath = resolved
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("strm: path %q is not a regular file", rawPath)
	}
	f, err := os.Open(openPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var target string
	sc := bufio.NewScanner(io.LimitReader(f, maxStrmFileBytes))
	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\xef\xbb\xbf"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		target = line
		break
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if target == "" {
		return nil, nil
	}

	var headers map[string]string
	if urlPart, pipePart, hasPipe := strings.Cut(target, "|"); hasPipe {
		target = strings.TrimSpace(urlPart)
		headers = parseKodiPipeHeaders(pipePart)
	}
	if target == "" {
		return nil, nil
	}

	// Strictly enforce http/https remote URL validation; only allow loopback URLs when
	// explicitly matched by exact host:port in allowed_loopback_hosts.
	if err := netutil.ValidateRemoteURLNoLoopback(target, true); err != nil {
		if !r.IsAllowedLoopbackHost(target) {
			return nil, fmt.Errorf("strm: unsafe target url: %w", err)
		}
	}

	return &plugins.StreamResolveResult{
		URL:     target,
		Headers: headers,
		Is302:   r.enable302.Load(),
	}, nil
}
