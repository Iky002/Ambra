package nfo

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/ambra-media/ambra/internal/plugins"
)

const (
	maxNFOFileSize  = 2 << 20 // 2 MiB
	defaultPriority = 10
)

var nfoEpisodeGroupIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

var _ plugins.DefaultConfigExporter = (*Provider)(nil)

// Provider implements plugins.MetadataProvider for local Kodi/Emby .nfo files.
type Provider struct {
	enabled  atomic.Bool
	priority atomic.Int64
}

func New() *Provider {
	p := &Provider{}
	p.enabled.Store(true)
	p.priority.Store(defaultPriority)
	return p
}

func (p *Provider) Manifest() plugins.Manifest {
	return plugins.Manifest{
		ID:          "ambra.builtin.nfo",
		Name:        "NFO Metadata Reader",
		Version:     "1.0.0",
		Description: "Reads local Kodi/Emby .nfo metadata files (<movie>, <tvshow>, <episodedetails>)",
		Author:      "Ambra",
		BuiltIn:     true,
		Enabled:     p.enabled.Load(),
		Priority:    int(p.priority.Load()),
		Kinds:       []plugins.Kind{plugins.KindMetadata},
	}
}

func (p *Provider) DefaultConfig() map[string]any {
	return map[string]any{
		"enabled":  p.enabled.Load(),
		"priority": int(p.priority.Load()),
	}
}

func (p *Provider) Configure(cfg map[string]any) error {
	if cfg == nil {
		return nil
	}
	if v, ok := cfg["enabled"].(bool); ok {
		p.enabled.Store(v)
	} else if v, ok := cfg["Enabled"].(bool); ok {
		p.enabled.Store(v)
	}
	for _, k := range []string{"priority", "Priority"} {
		if raw, exists := cfg[k]; exists {
			switch n := raw.(type) {
			case int:
				p.priority.Store(int64(n))
			case int64:
				p.priority.Store(n)
			case float64:
				p.priority.Store(int64(n))
			}
			break
		}
	}
	return nil
}

func isNFOSymlinkWithinDir(nfoPath string) bool {
	baseDir := filepath.Dir(filepath.Clean(nfoPath))
	realBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		realBase, err = filepath.Abs(baseDir)
		if err != nil {
			return false
		}
	}
	realTarget, err := filepath.EvalSymlinks(filepath.Clean(nfoPath))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(realBase, realTarget)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func readLimitedNFO(path string) ([]byte, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if linfo.IsDir() {
		return nil, fmt.Errorf("nfo path %q is a directory", path)
	}
	openPath := path
	if linfo.Mode()&os.ModeSymlink != 0 {
		realTarget, err := filepath.EvalSymlinks(filepath.Clean(path))
		if err != nil {
			return nil, err
		}
		if !isNFOSymlinkWithinDir(path) {
			return nil, fmt.Errorf("nfo symlink %q escapes media directory", path)
		}
		tfi, err := os.Stat(realTarget)
		if err != nil {
			return nil, err
		}
		if !tfi.Mode().IsRegular() {
			return nil, fmt.Errorf("nfo symlink target %q is not a regular file", path)
		}
		openPath = realTarget
	} else if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("nfo path %q is not a regular file", path)
	}
	f, err := os.Open(openPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("nfo path %q is not a regular file", path)
	}
	if fi.Size() > maxNFOFileSize {
		return nil, fmt.Errorf("nfo file exceeds maximum size of %d bytes", maxNFOFileSize)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxNFOFileSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxNFOFileSize {
		return nil, fmt.Errorf("nfo file exceeds maximum size of %d bytes", maxNFOFileSize)
	}
	return data, nil
}

func (p *Provider) FetchMetadata(_ context.Context, q plugins.MediaQuery) (*plugins.MetadataResult, error) {
	if !p.enabled.Load() || q.Path == "" {
		return nil, nil
	}
	candidates := candidateNFOPaths(q.ItemType, q.Path)
	for _, nfoPath := range candidates {
		data, err := readLimitedNFO(nfoPath)
		if err != nil {
			continue
		}
		res, err := ParseNFO(data)
		if err != nil {
			continue
		}
		return res, nil
	}
	return nil, nil
}

func candidateNFOPaths(itemType, mediaPath string) []string {
	var out []string
	info, err := os.Stat(mediaPath)
	isDir := err == nil && info.IsDir()

	switch strings.ToLower(itemType) {
	case "series":
		if isDir {
			out = append(out, filepath.Join(mediaPath, "tvshow.nfo"))
		} else {
			out = append(out, filepath.Join(filepath.Dir(mediaPath), "tvshow.nfo"))
		}
	case "season":
		if isDir {
			out = append(out, filepath.Join(mediaPath, "season.nfo"))
		}
	case "episode":
		if !isDir {
			ext := filepath.Ext(mediaPath)
			out = append(out, strings.TrimSuffix(mediaPath, ext)+".nfo")
		}
	default: // Movie / generic
		if isDir {
			out = append(out, filepath.Join(mediaPath, "movie.nfo"))
		} else {
			ext := filepath.Ext(mediaPath)
			out = append(out, strings.TrimSuffix(mediaPath, ext)+".nfo")
			out = append(out, filepath.Join(filepath.Dir(mediaPath), "movie.nfo"))
		}
	}
	return out
}

type xmlUniqueID struct {
	Type    string `xml:"type,attr"`
	Default bool   `xml:"default,attr"`
	Value   string `xml:",chardata"`
}

type xmlRating struct {
	Name    string  `xml:"name,attr"`
	Default bool    `xml:"default,attr"`
	Value   float64 `xml:"value"`
}

type xmlRatings struct {
	Ratings []xmlRating `xml:"rating"`
}

type xmlActor struct {
	Name string `xml:"name"`
	Role string `xml:"role"`
}

type xmlSet struct {
	Name    string `xml:"name"`
	RawText string `xml:",chardata"`
}

type xmlNFO struct {
	XMLName       xml.Name      `xml:""`
	Title         string        `xml:"title"`
	OriginalTitle string        `xml:"originaltitle"`
	Plot          string        `xml:"plot"`
	Outline       string        `xml:"outline"`
	Tagline       string        `xml:"tagline"`
	Year          string        `xml:"year"`
	Premiered     string        `xml:"premiered"`
	Aired         string        `xml:"aired"`
	ReleaseDate   string        `xml:"releasedate"`
	Rating        string        `xml:"rating"`
	Ratings       xmlRatings    `xml:"ratings"`
	MPAA          string        `xml:"mpaa"`
	LockData      string        `xml:"lockdata"`
	Set           *xmlSet       `xml:"set"`
	Genres        []string      `xml:"genre"`
	Studios       []string      `xml:"studio"`
	Tags          []string      `xml:"tag"`
	Actors        []xmlActor    `xml:"actor"`
	Directors     []string      `xml:"director"`
	Writers       []string      `xml:"writer"`
	Credits       []string      `xml:"credits"`
	TMDBID           string        `xml:"tmdbid"`
	IMDBID           string        `xml:"imdbid"`
	TVDBID           string        `xml:"tvdbid"`
	TMDBEpisodeGroup string        `xml:"tmdbepisodegroup"`
	EpisodeGroup     string        `xml:"episodegroup"`
	ID               string        `xml:"id"`
	UniqueIDs        []xmlUniqueID `xml:"uniqueid"`
}

// ParseNFO parses standard Kodi/Emby XML NFO content (<movie>, <tvshow>, <episodedetails>).
func ParseNFO(data []byte) (*plugins.MetadataResult, error) {
	// Strip UTF-8 BOM if present
	trimmed := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	var doc xmlNFO
	if err := xml.Unmarshal([]byte(trimmed), &doc); err != nil {
		return nil, err
	}

	res := &plugins.MetadataResult{
		Name:           strings.TrimSpace(doc.Title),
		OriginalTitle:  strings.TrimSpace(doc.OriginalTitle),
		Overview:       strings.TrimSpace(doc.Plot),
		Tagline:        strings.TrimSpace(doc.Tagline),
		OfficialRating: strings.TrimSpace(doc.MPAA),
		LockData:       parseNFOBool(doc.LockData),
		ProviderIDs:    make(map[string]string),
	}
	if doc.Set != nil {
		setName := strings.TrimSpace(doc.Set.Name)
		if setName == "" {
			setName = strings.TrimSpace(doc.Set.RawText)
		}
		if setName != "" {
			res.Collection = &plugins.CollectionMeta{Name: setName}
		}
	}
	if res.Overview == "" {
		res.Overview = strings.TrimSpace(doc.Outline)
	}
	if y, err := strconv.Atoi(strings.TrimSpace(doc.Year)); err == nil && y > 0 {
		res.Year = y
	}
	for _, dateStr := range []string{doc.Premiered, doc.Aired, doc.ReleaseDate} {
		dateStr = strings.TrimSpace(dateStr)
		if dateStr != "" {
			res.PremiereDate = dateStr
			if res.Year == 0 && len(dateStr) >= 4 {
				if y, err := strconv.Atoi(dateStr[:4]); err == nil && y > 1800 {
					res.Year = y
				}
			}
			break
		}
	}

	if r, err := strconv.ParseFloat(strings.TrimSpace(doc.Rating), 64); err == nil && r > 0 {
		res.CommunityRating = r
	} else if len(doc.Ratings.Ratings) > 0 {
		for _, rt := range doc.Ratings.Ratings {
			if rt.Default && rt.Value > 0 {
				res.CommunityRating = rt.Value
				break
			}
		}
		if res.CommunityRating == 0 && doc.Ratings.Ratings[0].Value > 0 {
			res.CommunityRating = doc.Ratings.Ratings[0].Value
		}
	}

	for _, g := range doc.Genres {
		if g = strings.TrimSpace(g); g != "" {
			res.Genres = append(res.Genres, g)
		}
	}
	for _, s := range doc.Studios {
		if s = strings.TrimSpace(s); s != "" {
			res.Studios = append(res.Studios, s)
		}
	}
	for _, t := range doc.Tags {
		if t = strings.TrimSpace(t); t != "" {
			res.Tags = append(res.Tags, t)
		}
	}

	for _, d := range doc.Directors {
		if d = strings.TrimSpace(d); d != "" {
			res.People = append(res.People, plugins.PersonCredit{Name: d, Type: "Director"})
		}
	}
	for _, w := range append(doc.Writers, doc.Credits...) {
		if w = strings.TrimSpace(w); w != "" {
			res.People = append(res.People, plugins.PersonCredit{Name: w, Type: "Writer"})
		}
	}
	for _, a := range doc.Actors {
		if name := strings.TrimSpace(a.Name); name != "" {
			res.People = append(res.People, plugins.PersonCredit{
				Name: name,
				Role: strings.TrimSpace(a.Role),
				Type: "Actor",
			})
		}
	}

	if v := strings.TrimSpace(doc.TMDBID); v != "" {
		res.ProviderIDs["tmdb"] = v
	}
	if v := strings.TrimSpace(doc.IMDBID); v != "" {
		res.ProviderIDs["imdb"] = v
	}
	if v := strings.TrimSpace(doc.TVDBID); v != "" {
		res.ProviderIDs["tvdb"] = v
	}
	if v := strings.TrimSpace(doc.TMDBEpisodeGroup); v != "" && nfoEpisodeGroupIDRe.MatchString(v) {
		res.ProviderIDs["TmdbEpisodeGroup"] = v
	} else if v := strings.TrimSpace(doc.EpisodeGroup); v != "" && nfoEpisodeGroupIDRe.MatchString(v) {
		res.ProviderIDs["TmdbEpisodeGroup"] = v
	}
	if v := strings.TrimSpace(doc.ID); v != "" && strings.HasPrefix(v, "tt") {
		if _, ok := res.ProviderIDs["imdb"]; !ok {
			res.ProviderIDs["imdb"] = v
		}
	}
	for _, uid := range doc.UniqueIDs {
		k := strings.ToLower(strings.TrimSpace(uid.Type))
		v := strings.TrimSpace(uid.Value)
		if k == "" || v == "" {
			continue
		}
		if k == "tmdbepisodegroup" {
			if !nfoEpisodeGroupIDRe.MatchString(v) {
				continue
			}
			k = "TmdbEpisodeGroup"
		}
		res.ProviderIDs[k] = v
	}
	return res, nil
}

func parseNFOBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes":
		return true
	default:
		return false
	}
}

// NFOVideoStream holds technical video stream attributes parsed from NFO <fileinfo><streamdetails><video>.
type NFOVideoStream struct {
	Codec             string
	Width             int
	Height            int
	Aspect            string
	DurationInSeconds float64
	HDRType           string
	BitDepth          int
}

// NFOAudioStream holds technical audio stream attributes parsed from NFO <fileinfo><streamdetails><audio>.
type NFOAudioStream struct {
	Codec    string
	Language string
	Channels int
}

// NFOSubtitleStream holds subtitle stream attributes parsed from NFO <fileinfo><streamdetails><subtitle>.
type NFOSubtitleStream struct {
	Language string
	Codec    string
}

// NFOStreamDetails holds parsed <fileinfo><streamdetails> entries from a Kodi/Emby/MoviePilot NFO file.
type NFOStreamDetails struct {
	Videos    []NFOVideoStream
	Audios    []NFOAudioStream
	Subtitles []NFOSubtitleStream
}

type xmlFileInfoDoc struct {
	FileInfo *xmlFileInfo `xml:"fileinfo"`
}

type xmlFileInfo struct {
	StreamDetails *xmlStreamDetails `xml:"streamdetails"`
}

type xmlStreamDetails struct {
	Videos    []xmlVideoStream    `xml:"video"`
	Audios    []xmlAudioStream    `xml:"audio"`
	Subtitles []xmlSubtitleStream `xml:"subtitle"`
}

type xmlVideoStream struct {
	Codec             string `xml:"codec"`
	Width             string `xml:"width"`
	Height            string `xml:"height"`
	Aspect            string `xml:"aspect"`
	DurationInSeconds string `xml:"durationinseconds"`
	HDRType           string `xml:"hdrtype"`
	BitDepth          string `xml:"bitdepth"`
}

type xmlAudioStream struct {
	Codec    string `xml:"codec"`
	Language string `xml:"language"`
	Channels string `xml:"channels"`
}

type xmlSubtitleStream struct {
	Language string `xml:"language"`
	Codec    string `xml:"codec"`
}

// ParseNFOStreamDetails reads a local NFO file safely (size/symlink/FIFO bounded) and extracts
// its <fileinfo><streamdetails> block if present. Returns (nil, nil) if the NFO has no streamdetails.
func ParseNFOStreamDetails(path string) (*NFOStreamDetails, error) {
	data, err := readLimitedNFO(path)
	if err != nil {
		return nil, err
	}
	return ParseNFOStreamDetailsBytes(data)
}

// ParseNFOStreamDetailsBytes parses <fileinfo><streamdetails> from raw NFO XML bytes.
// Returns (nil, nil) when no <fileinfo><streamdetails> entries exist.
func ParseNFOStreamDetailsBytes(data []byte) (*NFOStreamDetails, error) {
	trimmed := strings.TrimPrefix(string(data), "\xef\xbb\xbf")
	var doc xmlFileInfoDoc
	if err := xml.Unmarshal([]byte(trimmed), &doc); err != nil {
		return nil, err
	}
	if doc.FileInfo == nil || doc.FileInfo.StreamDetails == nil {
		return nil, nil
	}
	sd := doc.FileInfo.StreamDetails
	out := &NFOStreamDetails{}
	for _, v := range sd.Videos {
		w, _ := strconv.Atoi(strings.TrimSpace(v.Width))
		h, _ := strconv.Atoi(strings.TrimSpace(v.Height))
		dur, _ := strconv.ParseFloat(strings.TrimSpace(v.DurationInSeconds), 64)
		bd, _ := strconv.Atoi(strings.TrimSpace(v.BitDepth))
		codec := strings.ToLower(strings.TrimSpace(v.Codec))
		aspect := strings.TrimSpace(v.Aspect)
		hdr := strings.TrimSpace(v.HDRType)
		if codec == "" && w <= 0 && h <= 0 && dur <= 0 && hdr == "" {
			continue
		}
		out.Videos = append(out.Videos, NFOVideoStream{
			Codec:             codec,
			Width:             w,
			Height:            h,
			Aspect:            aspect,
			DurationInSeconds: dur,
			HDRType:           hdr,
			BitDepth:          bd,
		})
	}
	for _, a := range sd.Audios {
		ch, _ := strconv.Atoi(strings.TrimSpace(a.Channels))
		codec := strings.ToLower(strings.TrimSpace(a.Codec))
		lang := strings.ToLower(strings.TrimSpace(a.Language))
		if codec == "" && ch <= 0 && lang == "" {
			continue
		}
		out.Audios = append(out.Audios, NFOAudioStream{
			Codec:    codec,
			Language: lang,
			Channels: ch,
		})
	}
	for _, s := range sd.Subtitles {
		lang := strings.ToLower(strings.TrimSpace(s.Language))
		codec := strings.ToLower(strings.TrimSpace(s.Codec))
		if lang == "" && codec == "" {
			continue
		}
		out.Subtitles = append(out.Subtitles, NFOSubtitleStream{
			Language: lang,
			Codec:    codec,
		})
	}
	if len(out.Videos) == 0 && len(out.Audios) == 0 && len(out.Subtitles) == 0 {
		return nil, nil
	}
	return out, nil
}
