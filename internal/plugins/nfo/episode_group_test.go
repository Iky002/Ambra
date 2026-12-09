package nfo

import "testing"

func TestParseNFO_EpisodeGroupTags(t *testing.T) {
	t.Run("tmdbepisodegroup tag", func(t *testing.T) {
		xml := `<?xml version="1.0" encoding="utf-8"?>
<tvshow>
  <title>One Piece</title>
  <tmdbid>37854</tmdbid>
  <tmdbepisodegroup>5acf93e60e0a26346d0000ce</tmdbepisodegroup>
</tvshow>`
		res, err := ParseNFO([]byte(xml))
		if err != nil {
			t.Fatalf("ParseNFO: %v", err)
		}
		if res.ProviderIDs["tmdb"] != "37854" {
			t.Fatalf("tmdb = %q, want 37854", res.ProviderIDs["tmdb"])
		}
		if res.ProviderIDs["TmdbEpisodeGroup"] != "5acf93e60e0a26346d0000ce" {
			t.Fatalf("TmdbEpisodeGroup = %q, want 5acf93e60e0a26346d0000ce", res.ProviderIDs["TmdbEpisodeGroup"])
		}
	})

	t.Run("episodegroup tag fallback", func(t *testing.T) {
		xml := `<?xml version="1.0" encoding="utf-8"?>
<tvshow>
  <title>One Piece</title>
  <episodegroup>arc_group_123</episodegroup>
</tvshow>`
		res, err := ParseNFO([]byte(xml))
		if err != nil {
			t.Fatalf("ParseNFO: %v", err)
		}
		if res.ProviderIDs["TmdbEpisodeGroup"] != "arc_group_123" {
			t.Fatalf("TmdbEpisodeGroup = %q, want arc_group_123", res.ProviderIDs["TmdbEpisodeGroup"])
		}
	})

	t.Run("tmdbepisodegroup takes precedence over episodegroup", func(t *testing.T) {
		xml := `<?xml version="1.0" encoding="utf-8"?>
<tvshow>
  <title>One Piece</title>
  <tmdbepisodegroup>primary_grp</tmdbepisodegroup>
  <episodegroup>fallback_grp</episodegroup>
</tvshow>`
		res, err := ParseNFO([]byte(xml))
		if err != nil {
			t.Fatalf("ParseNFO: %v", err)
		}
		if res.ProviderIDs["TmdbEpisodeGroup"] != "primary_grp" {
			t.Fatalf("TmdbEpisodeGroup = %q, want primary_grp", res.ProviderIDs["TmdbEpisodeGroup"])
		}
	})

	t.Run("invalid episode group values are ignored", func(t *testing.T) {
		xml := `<?xml version="1.0" encoding="utf-8"?>
<tvshow>
  <title>One Piece</title>
  <tmdbepisodegroup>..</tmdbepisodegroup>
  <episodegroup>../evil</episodegroup>
  <uniqueid type="tmdbepisodegroup">a/b</uniqueid>
</tvshow>`
		res, err := ParseNFO([]byte(xml))
		if err != nil {
			t.Fatalf("ParseNFO: %v", err)
		}
		if got := res.ProviderIDs["TmdbEpisodeGroup"]; got != "" {
			t.Fatalf("expected invalid TmdbEpisodeGroup ignored, got %q", got)
		}
		if _, dup := res.ProviderIDs["tmdbepisodegroup"]; dup {
			t.Fatalf("expected no lowercase tmdbepisodegroup key, got %+v", res.ProviderIDs)
		}
	})

	t.Run("invalid tmdbepisodegroup falls back to valid episodegroup", func(t *testing.T) {
		xml := `<?xml version="1.0" encoding="utf-8"?>
<tvshow>
  <title>One Piece</title>
  <tmdbepisodegroup>..</tmdbepisodegroup>
  <episodegroup>valid_arc_42</episodegroup>
</tvshow>`
		res, err := ParseNFO([]byte(xml))
		if err != nil {
			t.Fatalf("ParseNFO: %v", err)
		}
		if got := res.ProviderIDs["TmdbEpisodeGroup"]; got != "valid_arc_42" {
			t.Fatalf("TmdbEpisodeGroup = %q, want valid_arc_42", got)
		}
	})

	t.Run("uniqueid tmdbepisodegroup canonicalizes to TmdbEpisodeGroup without duplicates", func(t *testing.T) {
		xml := `<?xml version="1.0" encoding="utf-8"?>
<tvshow>
  <title>One Piece</title>
  <tmdbepisodegroup>primary_grp</tmdbepisodegroup>
  <uniqueid type="TmdbEpisodeGroup">canonical_uid_grp</uniqueid>
</tvshow>`
		res, err := ParseNFO([]byte(xml))
		if err != nil {
			t.Fatalf("ParseNFO: %v", err)
		}
		if got := res.ProviderIDs["TmdbEpisodeGroup"]; got != "canonical_uid_grp" {
			t.Fatalf("TmdbEpisodeGroup = %q, want canonical_uid_grp", got)
		}
		if _, dup := res.ProviderIDs["tmdbepisodegroup"]; dup {
			t.Fatalf("duplicate lowercase tmdbepisodegroup key emitted: %+v", res.ProviderIDs)
		}
	})
}
