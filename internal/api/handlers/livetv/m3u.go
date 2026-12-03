package livetv

import (
	"bufio"
	"io"
	"strconv"
	"strings"
)

// M3UChannel represents a single channel entry parsed from an M3U/M3U8 playlist.
type M3UChannel struct {
	TvgID         string   `json:"TvgId,omitempty"`
	TvgName       string   `json:"TvgName,omitempty"`
	TvgLogo       string   `json:"TvgLogo,omitempty"`
	GroupTitle    string   `json:"GroupTitle,omitempty"`
	Number        string   `json:"Number,omitempty"`
	Name          string   `json:"Name"`
	URL           string   `json:"Url"`
	Catchup       string   `json:"Catchup,omitempty"`
	CatchupSource string   `json:"CatchupSource,omitempty"`
	CatchupDays   int      `json:"CatchupDays,omitempty"`
	BackupURLs    []string `json:"BackupUrls,omitempty"`
}

// maxM3UChannels caps the number of channels parsed from a single M3U playlist to prevent OOM.
const maxM3UChannels = 10000

// maxM3UBackupURLs caps backup failover stream URLs per channel.
const maxM3UBackupURLs = 5

// ParseM3U parses an M3U/M3U8 playlist from r and extracts channel metadata and stream URLs.
// Entries sharing the same non-empty tvg-id with distinct URLs are merged into BackupURLs
// (up to 5 backups) on the primary channel.
func ParseM3U(r io.Reader) ([]M3UChannel, error) {
	return parseM3U(r, false)
}

// ParseM3UWithFailover parses an M3U/M3U8 playlist from r and merges failover URLs into BackupURLs
// both when entries share a non-empty tvg-id and when entries without a tvg-id share the exact
// normalized Name and GroupTitle.
func ParseM3UWithFailover(r io.Reader) ([]M3UChannel, error) {
	return parseM3U(r, true)
}

func parseM3U(r io.Reader, mergeByNameGroup bool) ([]M3UChannel, error) {
	scanner := bufio.NewScanner(r)
	// Support long playlist lines (e.g. embedded logos or long query strings).
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var channels []M3UChannel
	byTvgID := make(map[string]int)
	byNameGroup := make(map[string]int)
	var pending *M3UChannel
	autoNum := 1

	for scanner.Scan() {
		if len(channels) >= maxM3UChannels {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		line = strings.TrimPrefix(line, "\uFEFF") // Strip UTF-8 BOM if present.
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			ch := parseExtInf(strings.TrimPrefix(line, "#EXTINF:"))
			pending = &ch
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}

		var ch M3UChannel
		if pending != nil {
			ch = *pending
			pending = nil
		}
		ch.URL = line
		if ch.Name == "" {
			if ch.TvgName != "" {
				ch.Name = ch.TvgName
			} else {
				ch.Name = line
			}
		}

		// Merge failover backup URLs when sharing a non-empty tvg-id (or normalized Name+Group in failover mode).
		tvgKey := strings.ToLower(strings.TrimSpace(ch.TvgID))
		if tvgKey != "" {
			if idx, exists := byTvgID[tvgKey]; exists {
				appendBackupURL(&channels[idx], ch.URL)
				continue
			}
		} else if mergeByNameGroup {
			ngKey := strings.ToLower(strings.TrimSpace(ch.Name)) + "\x00" + strings.ToLower(strings.TrimSpace(ch.GroupTitle))
			if strings.TrimSpace(ch.Name) != "" {
				if idx, exists := byNameGroup[ngKey]; exists {
					appendBackupURL(&channels[idx], ch.URL)
					continue
				}
			}
		}

		if ch.Number == "" {
			ch.Number = strconv.Itoa(autoNum)
		}
		autoNum++
		idx := len(channels)
		channels = append(channels, ch)
		if tvgKey != "" {
			byTvgID[tvgKey] = idx
		} else if mergeByNameGroup && strings.TrimSpace(ch.Name) != "" {
			ngKey := strings.ToLower(strings.TrimSpace(ch.Name)) + "\x00" + strings.ToLower(strings.TrimSpace(ch.GroupTitle))
			byNameGroup[ngKey] = idx
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return channels, nil
}

func appendBackupURL(primary *M3UChannel, candidate string) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || candidate == strings.TrimSpace(primary.URL) {
		return
	}
	if len(primary.BackupURLs) >= maxM3UBackupURLs {
		return
	}
	for _, existing := range primary.BackupURLs {
		if existing == candidate {
			return
		}
	}
	primary.BackupURLs = append(primary.BackupURLs, candidate)
}

// ParseM3UString parses an M3U playlist directly from a string.
func ParseM3UString(content string) ([]M3UChannel, error) {
	return ParseM3U(strings.NewReader(content))
}

func parseExtInf(rest string) M3UChannel {
	var ch M3UChannel

	// Split metadata section from trailing channel display name on the first comma outside quotes.
	metaPart := rest
	inQuotes := false
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case '"':
			inQuotes = !inQuotes
		case ',':
			if !inQuotes {
				metaPart = rest[:i]
				ch.Name = strings.TrimSpace(rest[i+1:])
				goto parseAttrs
			}
		}
	}

parseAttrs:
	attrs := parseAttributes(metaPart)
	ch.TvgID = attrs["tvg-id"]
	ch.TvgName = attrs["tvg-name"]
	ch.TvgLogo = attrs["tvg-logo"]
	ch.GroupTitle = attrs["group-title"]
	ch.Number = attrs["tvg-chno"]
	if ch.Number == "" {
		ch.Number = attrs["channel-number"]
	}
	ch.Catchup = strings.TrimSpace(attrs["catchup"])
	ch.CatchupSource = strings.TrimSpace(attrs["catchup-source"])
	if rawDays := strings.TrimSpace(attrs["catchup-days"]); rawDays != "" {
		if d, err := strconv.Atoi(rawDays); err == nil && d > 0 {
			ch.CatchupDays = d
		}
	}
	return ch
}

func parseAttributes(s string) map[string]string {
	attrs := make(map[string]string)
	i := 0
	n := len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		// Read key up to '=' or whitespace.
		start := i
		for i < n && s[i] != '=' && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		if i >= n || s[i] != '=' {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(s[start:i]))
		i++ // skip '='
		if i >= n {
			break
		}

		var val string
		if s[i] == '"' {
			i++
			valStart := i
			for i < n && s[i] != '"' {
				i++
			}
			val = s[valStart:i]
			if i < n && s[i] == '"' {
				i++
			}
		} else {
			valStart := i
			for i < n && s[i] != ' ' && s[i] != '\t' {
				i++
			}
			val = s[valStart:i]
		}
		if key != "" {
			attrs[key] = val
		}
	}
	return attrs
}
