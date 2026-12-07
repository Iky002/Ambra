package books

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

const (
	// MaxCoverBytes caps cover image extraction to prevent memory exhaustion.
	MaxCoverBytes = 16 << 20 // 16 MiB
	// MaxEPUBResourceBytes caps single EPUB chapter/resource reads.
	MaxEPUBResourceBytes = 16 << 20 // 16 MiB
	// MaxCBZPageBytes caps single CBZ page image reads.
	MaxCBZPageBytes = 32 << 20 // 32 MiB
	// MaxZipEntries caps the number of entries in an EPUB or CBZ archive to prevent zip-entry bombs.
	MaxZipEntries = 10000
)

var (
	// ErrUnsupportedFormat indicates the file extension is not a supported book format.
	ErrUnsupportedFormat = errors.New("books: unsupported format")
	// ErrInvalidBook indicates the file is corrupted or does not match its format.
	ErrInvalidBook = errors.New("books: invalid book file")
	// ErrChapterOutOfRange indicates the requested chapter index is out of bounds.
	ErrChapterOutOfRange = errors.New("books: chapter index out of range")
	// ErrPageOutOfRange indicates the requested page index is out of bounds.
	ErrPageOutOfRange = errors.New("books: page index out of range")
	// ErrResourceNotFound indicates the requested embedded resource does not exist.
	ErrResourceNotFound = errors.New("books: resource not found")
	// ErrInvalidPath indicates a malformed or path-traversal resource path.
	ErrInvalidPath = errors.New("books: invalid resource path")
	// ErrResourceTooLarge indicates an embedded entry exceeds the safety read limit.
	ErrResourceTooLarge = errors.New("books: resource exceeds maximum allowed size")
)

// InspectOptions configures metadata extraction behavior.
type InspectOptions struct {
	IncludeCover bool
}

// ChapterInfo describes a single chapter/spine entry within a book.
type ChapterInfo struct {
	Index int    `json:"index"`
	Title string `json:"title"`
	Href  string `json:"href,omitempty"`
}

// BookMetadata holds unified metadata extracted from an EPUB, CBZ, or PDF file.
type BookMetadata struct {
	Format     string        `json:"format"` // "epub", "cbz", "pdf"
	Title      string        `json:"title"`
	Author     string        `json:"author,omitempty"`
	Overview   string        `json:"overview,omitempty"`
	Language   string        `json:"language,omitempty"`
	PageCount  int           `json:"page_count"`
	Chapters   []ChapterInfo `json:"chapters"`
	CoverBytes []byte        `json:"-"`
	CoverExt   string        `json:"-"`
}

// DetectFormat returns the normalized book format ("epub", "cbz", "pdf") for filePath,
// or "" if the extension is not recognized.
func DetectFormat(filePath string) string {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(filePath))) {
	case ".epub":
		return "epub"
	case ".cbz":
		return "cbz"
	case ".pdf":
		return "pdf"
	default:
		return ""
	}
}

// Inspect extracts metadata, chapter/page structure, and optional cover image
// from an EPUB, CBZ, or PDF file at filePath.
func Inspect(filePath string) (*BookMetadata, error) {
	return InspectWithOptions(filePath, InspectOptions{IncludeCover: true})
}

// InspectWithoutCover extracts metadata and chapter/page structure without
// decompressing cover image bytes.
func InspectWithoutCover(filePath string) (*BookMetadata, error) {
	return InspectWithOptions(filePath, InspectOptions{IncludeCover: false})
}

// InspectWithOptions extracts metadata and chapter/page structure according to opts.
func InspectWithOptions(filePath string, opts InspectOptions) (*BookMetadata, error) {
	switch DetectFormat(filePath) {
	case "epub":
		return inspectEPUB(filePath, opts.IncludeCover)
	case "cbz":
		return inspectCBZ(filePath, opts.IncludeCover)
	case "pdf":
		return inspectPDF(filePath)
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedFormat, filepath.Ext(filePath))
	}
}

func cleanTitleFromFilename(filePath string) string {
	base := filepath.Base(filePath)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	stem = strings.ReplaceAll(stem, "_", " ")
	stem = strings.TrimSpace(stem)
	if stem == "" {
		return "Untitled"
	}
	return stem
}

func contentTypeForExt(ext string) string {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".avif":
		return "image/avif"
	case ".svg":
		return "image/svg+xml"
	case ".css":
		return "text/css; charset=utf-8"
	case ".xhtml", ".html", ".htm":
		return "application/xhtml+xml; charset=utf-8"
	case ".xml", ".opf", ".ncx":
		return "application/xml; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".otf":
		return "font/otf"
	case ".pdf":
		return "application/pdf"
	case ".epub":
		return "application/epub+zip"
	case ".cbz":
		return "application/vnd.comicbook+zip"
	default:
		return "application/octet-stream"
	}
}

func extForImageMediaType(mediaType string) string {
	mt := strings.ToLower(strings.TrimSpace(strings.Split(mediaType, ";")[0]))
	switch mt {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/avif":
		return ".avif"
	default:
		return ""
	}
}

func isComicImageExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif":
		return true
	default:
		return false
	}
}

// IsAllowedCoverExt reports whether ext is a safe raster image extension for book covers.
func IsAllowedCoverExt(ext string) bool {
	return isComicImageExt(ext)
}

// IsAllowedResourceExt reports whether ext is permitted to be served by /Books/{Id}/Resource/*.
func IsAllowedResourceExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif",
		".woff", ".woff2", ".ttf", ".otf",
		".css":
		return true
	default:
		return false
	}
}

// IsAllowedResourceContentType reports whether ct is a non-active MIME type permitted
// to be served by /Books/{Id}/Resource/* (raster images, fonts, and CSS only).
func IsAllowedResourceContentType(ct string) bool {
	mt := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	switch mt {
	case "image/jpeg", "image/png", "image/webp", "image/gif", "image/avif",
		"font/woff", "font/woff2", "font/ttf", "font/otf",
		"text/css":
		return true
	default:
		return false
	}
}
