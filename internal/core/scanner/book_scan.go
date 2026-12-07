package scanner

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/ambra-media/ambra/internal/core/books"
	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func isBookLibrary(lib *sqlite.LibraryRecord) bool {
	if lib == nil {
		return false
	}
	return strings.EqualFold(lib.CollectionType, "books") ||
		strings.EqualFold(lib.CollectionType, "mixed") ||
		strings.EqualFold(lib.CollectionType, "audiobooks")
}

func isAudioBookLibrary(lib *sqlite.LibraryRecord) bool {
	if lib == nil {
		return false
	}
	return strings.EqualFold(lib.CollectionType, "books") ||
		strings.EqualFold(lib.CollectionType, "audiobooks")
}

func (s *Scanner) indexBook(ctx context.Context, lib *sqlite.LibraryRecord, mediaPath string) (bool, error) {
	info, err := os.Stat(mediaPath)
	if err != nil {
		return false, err
	}
	mtime := info.ModTime().Unix()
	size := info.Size()

	existing, err := s.repo.FindItemByMediaSourcePath(ctx, lib.ID, mediaPath)
	if err == nil && existing != nil {
		if s.isMediaSourceUnchanged(ctx, existing, mediaPath, size, mtime) {
			return false, nil
		}
	}

	meta, err := books.Inspect(mediaPath)
	if err != nil {
		return false, err
	}

	itemID := guid.New()
	if existing != nil {
		itemID = existing.ID
	}

	title := strings.TrimSpace(meta.Title)
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))
	}

	rec := &sqlite.ItemRecord{
		ID:        itemID,
		LibraryID: lib.ID,
		ParentID:  lib.ID,
		Type:      "Book",
		MediaType: "Book",
		IsFolder:  false,
		Name:      title,
		SortName:  strings.ToLower(title),
		Container: meta.Format,
		Path:      mediaPath,
		FileSize:  &size,
		FileMtime: &mtime,
		Etag:      computeEtag(mediaPath, size, mtime),
		Extra: sqlite.ItemExtra{
			Overview: meta.Overview,
		},
	}
	if meta.Author != "" {
		rec.Extra.Artists = []string{meta.Author}
		rec.Extra.AlbumArtist = meta.Author
	}
	if existing != nil {
		rec.DateCreated = existing.DateCreated
		preserveExistingItemOnRescan(existing, rec)
	}

	if err := s.repo.UpsertItem(ctx, rec); err != nil {
		return false, err
	}
	if err := s.repo.ReplaceItemAncestors(ctx, rec.ID, []sqlite.AncestorLink{
		{AncestorID: lib.ID, Depth: 1},
	}); err != nil {
		return false, err
	}

	ms := s.buildMediaSource(rec, mediaPath, size, mtime, false, meta.Format, nil)
	if err := s.repo.UpsertMediaSourceAndStreams(ctx, rec.ID, ms); err != nil {
		return false, err
	}

	if meta.Author != "" && !isFieldLocked(rec, "People") {
		_ = s.repo.ReplaceItemPeople(ctx, rec.ID, []sqlite.PersonInput{
			{
				Name:      meta.Author,
				Type:      "Author",
				SortOrder: 0,
			},
		})
	}

	if len(meta.CoverBytes) > 0 && s.isMissingPrimaryImage(ctx, rec.ID) {
		s.saveBookCoverImage(ctx, rec.ID, meta.CoverBytes, meta.CoverExt)
	}

	titleTokens := TokenizeForFTS(rec.Name, meta.Author, meta.Overview)
	_ = s.repo.UpsertSearchFTS(ctx, rec.ID, rec.Name, titleTokens, "", "", meta.Author)

	return true, nil
}

func (s *Scanner) saveBookCoverImage(ctx context.Context, itemID string, coverBytes []byte, coverExt string) bool {
	if s.repo == nil || itemID == "" || len(coverBytes) == 0 {
		return false
	}
	ext := strings.ToLower(strings.TrimSpace(coverExt))
	if ext == ".jpeg" {
		ext = ".jpg"
	}
	if !books.IsAllowedCoverExt(ext) {
		return false
	}

	destPath := filepath.Join(s.imageStorageDir(), itemID, "primary"+ext)
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return false
	}

	unlock := s.lockPicDest(destPath)
	defer unlock()

	if linfo, lerr := os.Lstat(destPath); lerr == nil {
		if linfo.IsDir() || linfo.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(destPath), ".ambra-book-cover-*"+ext)
	if err != nil {
		return false
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(coverBytes); err != nil {
		_ = tmpFile.Close()
		return false
	}
	if err := tmpFile.Close(); err != nil {
		return false
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return false
	}
	cleanupTmp = false

	info, err := os.Stat(destPath)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return false
	}

	tag := computeEtag(destPath, info.Size(), info.ModTime().Unix())
	return s.repo.UpsertImage(ctx, &sqlite.ImageRecord{
		ItemID:     itemID,
		ImageType:  "Primary",
		ImageIndex: 0,
		Path:       destPath,
		Tag:        tag,
	}) == nil
}
