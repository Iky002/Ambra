package books

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
)

const maxPDFScanBytes = 32 << 20 // 32 MiB cap for lightweight page-count scan

var (
	rePDFPagesCount = regexp.MustCompile(`/Type\s*/Pages\b[\s\S]{0,512}?/Count\s+(\d+)`)
	rePDFCountPages = regexp.MustCompile(`/Count\s+(\d+)[\s\S]{0,512}?/Type\s*/Pages\b`)
	rePDFPageObj    = regexp.MustCompile(`/Type\s*/Page(?:[^a-zA-Z]|$)`)
)

func inspectPDF(filePath string) (*BookMetadata, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var header [8]byte
	n, err := io.ReadFull(f, header[:5])
	if err != nil || n < 5 || !bytes.Equal(header[:5], []byte("%PDF-")) {
		return nil, fmt.Errorf("%w: missing %%PDF- header", ErrInvalidBook)
	}

	// Read up to maxPDFScanBytes for lightweight page count heuristic.
	rest, err := io.ReadAll(io.LimitReader(f, maxPDFScanBytes))
	if err != nil {
		return nil, err
	}
	data := append(header[:n], rest...)

	pageCount := estimatePDFPageCount(data)
	return &BookMetadata{
		Format:    "pdf",
		Title:     cleanTitleFromFilename(filePath),
		PageCount: pageCount,
		Chapters:  []ChapterInfo{},
	}, nil
}

// estimatePDFPageCount uses a lightweight pure-Go heuristic over uncompressed PDF dictionaries.
// Returns 0 gracefully if compressed object streams hide page objects.
func estimatePDFPageCount(data []byte) int {
	maxCount := 0
	for _, re := range []*regexp.Regexp{rePDFPagesCount, rePDFCountPages} {
		for _, m := range re.FindAllSubmatch(data, -1) {
			if len(m) >= 2 {
				if v, err := strconv.Atoi(string(m[1])); err == nil && v > maxCount {
					maxCount = v
				}
			}
		}
	}
	if maxCount > 0 {
		return maxCount
	}
	return len(rePDFPageObj.FindAllIndex(data, -1))
}
