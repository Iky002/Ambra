package books

import (
	"archive/zip"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
)

func inspectCBZ(filePath string, includeCover bool) (*BookMetadata, error) {
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidBook, err)
	}
	defer zr.Close()

	entries, err := listCBZImageEntries(zr.File)
	if err != nil {
		return nil, err
	}
	meta := &BookMetadata{
		Format:    "cbz",
		Title:     cleanTitleFromFilename(filePath),
		PageCount: len(entries),
		Chapters:  []ChapterInfo{},
	}

	if includeCover && len(entries) > 0 {
		coverData, err := readZipFileCapped(entries[0], MaxCoverBytes)
		if err == nil && len(coverData) > 0 {
			meta.CoverBytes = coverData
			ext := strings.ToLower(path.Ext(entries[0].Name))
			if ext == ".jpeg" {
				ext = ".jpg"
			}
			if ext == "" {
				ext = ".jpg"
			}
			meta.CoverExt = ext
		}
	}

	return meta, nil
}

// ReadPage reads the 0-indexed page image from a CBZ archive.
func ReadPage(filePath string, index int) ([]byte, string, error) {
	if index < 0 {
		return nil, "", ErrPageOutOfRange
	}
	zr, err := zip.OpenReader(filePath)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrInvalidBook, err)
	}
	defer zr.Close()

	entries, err := listCBZImageEntries(zr.File)
	if err != nil {
		return nil, "", err
	}
	if index >= len(entries) {
		return nil, "", ErrPageOutOfRange
	}

	entry := entries[index]
	data, err := readZipFileCapped(entry, MaxCBZPageBytes)
	if err != nil {
		return nil, "", err
	}
	ct := contentTypeForExt(path.Ext(entry.Name))
	if ct == "application/octet-stream" && len(data) > 0 {
		ct = http.DetectContentType(data)
	}
	return data, ct, nil
}

func listCBZImageEntries(files []*zip.File) ([]*zip.File, error) {
	if len(files) > MaxZipEntries {
		return nil, fmt.Errorf("%w: archive exceeds %d entries", ErrInvalidBook, MaxZipEntries)
	}
	var out []*zip.File
	for _, f := range files {
		if f.FileInfo().IsDir() {
			continue
		}
		if shouldSkipArchiveEntry(f.Name) {
			continue
		}
		if !isComicImageExt(path.Ext(f.Name)) {
			continue
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		return naturalLess(out[i].Name, out[j].Name)
	})
	return out, nil
}

func shouldSkipArchiveEntry(name string) bool {
	cleaned := strings.ReplaceAll(name, "\\", "/")
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "" {
			continue
		}
		if seg == "__MACOSX" || strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func readZipFileCapped(f *zip.File, maxBytes int64) ([]byte, error) {
	if f.UncompressedSize64 > uint64(maxBytes) {
		return nil, ErrResourceTooLarge
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	data, err := io.ReadAll(io.LimitReader(rc, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, ErrResourceTooLarge
	}
	return data, nil
}

// naturalLess compares two strings with natural numeric ordering (e.g., "page2.jpg" < "page10.jpg").
func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		ca, cb := a[ia], b[ib]
		if isASCIIDigit(ca) && isASCIIDigit(cb) {
			// Skip leading zeros for numeric comparison, but remember original lengths for tie-breaking.
			startA := ia
			for ia < len(a) && isASCIIDigit(a[ia]) {
				ia++
			}
			startB := ib
			for ib < len(b) && isASCIIDigit(b[ib]) {
				ib++
			}
			numA := strings.TrimLeft(a[startA:ia], "0")
			numB := strings.TrimLeft(b[startB:ib], "0")
			if len(numA) != len(numB) {
				return len(numA) < len(numB)
			}
			if numA != numB {
				return numA < numB
			}
			// Equal numeric value; shorter raw digit run sorts first (e.g. "1" before "01").
			if (ia - startA) != (ib - startB) {
				return (ia - startA) < (ib - startB)
			}
			continue
		}
		la := toLowerASCII(ca)
		lb := toLowerASCII(cb)
		if la != lb {
			return la < lb
		}
		ia++
		ib++
	}
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}
