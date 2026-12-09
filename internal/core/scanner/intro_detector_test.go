package scanner

import (
	"context"
	"encoding/binary"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

func synthSinePCM(sampleRate, seconds int, amp, freqHz float64) []byte {
	total := sampleRate * seconds
	buf := make([]byte, total*2)
	for i := 0; i < total; i++ {
		v := amp * math.Sin(2*math.Pi*freqHz*float64(i)/float64(sampleRate))
		s := int16(math.Round(v * 32767.0))
		binary.LittleEndian.PutUint16(buf[i*2:i*2+2], uint16(s))
	}
	return buf
}

func makeDeterministicFrames(n int, seed int) []AudioFeatureFrame {
	rng := rand.New(rand.NewSource(int64(seed)))
	out := make([]AudioFeatureFrame, n)
	for i := 0; i < n; i++ {
		out[i] = AudioFeatureFrame{
			Energy:           0.05 + 0.45*rng.Float64(),
			ZeroCrossingRate: 0.02 + 0.30*rng.Float64(),
		}
	}
	return out
}

func TestComputeAudioFeatures(t *testing.T) {
	if got := ComputeAudioFeatures(nil, 8000); got != nil {
		t.Fatalf("expected nil for empty pcm, got %v", got)
	}

	// 2 seconds of 440Hz sine at 0.5 amplitude + 1 second of silence + trailing <0.5s fragment (ignored)
	pcm := append(synthSinePCM(8000, 2, 0.5, 440), synthSinePCM(8000, 1, 0.0, 440)...)
	pcm = append(pcm, make([]byte, 1000)...) // 500 samples < 4000 minSamples

	frames := ComputeAudioFeatures(pcm, 0) // 0 defaults to 8000Hz
	if len(frames) != 3 {
		t.Fatalf("expected 3 feature frames, got %d", len(frames))
	}
	// RMS of 0.5*sin is 0.5/sqrt(2) ~= 0.3535
	if math.Abs(frames[0].Energy-0.3535) > 0.02 {
		t.Fatalf("frame[0] RMS energy = %.4f, want ~0.3535", frames[0].Energy)
	}
	// 440Hz has ~880 zero crossings per 8000 samples => ~0.11
	if math.Abs(frames[0].ZeroCrossingRate-0.11) > 0.015 {
		t.Fatalf("frame[0] ZCR = %.4f, want ~0.11", frames[0].ZeroCrossingRate)
	}
	if frames[2].Energy != 0 || frames[2].ZeroCrossingRate != 0 {
		t.Fatalf("expected silent frame[2] to be 0, got %+v", frames[2])
	}
}

func TestNormalizedFeatureCorrelation(t *testing.T) {
	if got := NormalizedFeatureCorrelation(nil, nil); got != 0 {
		t.Fatalf("empty correlation = %f, want 0", got)
	}
	a := makeDeterministicFrames(30, 1)
	if got := NormalizedFeatureCorrelation(a, a[:10]); got != 0 {
		t.Fatalf("mismatched len correlation = %f, want 0", got)
	}
	if got := NormalizedFeatureCorrelation(a, a); got < 0.999 {
		t.Fatalf("self correlation = %f, want ~1.0", got)
	}

	// Near-silent window must return 0 (reject false matches on silence)
	silent := make([]AudioFeatureFrame, 20)
	for i := range silent {
		silent[i] = AudioFeatureFrame{Energy: 0.001 * float64(i%3), ZeroCrossingRate: 0.01 * float64(i%4)}
	}
	if got := NormalizedFeatureCorrelation(silent, silent); got != 0 {
		t.Fatalf("near-silent correlation = %f, want 0", got)
	}

	// Constant ZCR + varying Energy -> falls back to Energy correlation
	constZCR := make([]AudioFeatureFrame, 20)
	for i := range constZCR {
		constZCR[i] = AudioFeatureFrame{Energy: 0.1 + 0.02*float64(i), ZeroCrossingRate: 0.1}
	}
	if got := NormalizedFeatureCorrelation(constZCR, constZCR); got < 0.999 {
		t.Fatalf("energy-only correlation = %f, want ~1.0", got)
	}

	// Constant Energy + varying ZCR -> falls back to ZCR correlation
	constEnergy := make([]AudioFeatureFrame, 20)
	for i := range constEnergy {
		constEnergy[i] = AudioFeatureFrame{Energy: 0.2, ZeroCrossingRate: 0.05 + 0.01*float64(i)}
	}
	if got := NormalizedFeatureCorrelation(constEnergy, constEnergy); got < 0.999 {
		t.Fatalf("zcr-only correlation = %f, want ~1.0", got)
	}

	// Both constant -> 0
	allConst := make([]AudioFeatureFrame, 20)
	for i := range allConst {
		allConst[i] = AudioFeatureFrame{Energy: 0.2, ZeroCrossingRate: 0.1}
	}
	if got := NormalizedFeatureCorrelation(allConst, allConst); got != 0 {
		t.Fatalf("constant correlation = %f, want 0", got)
	}
}

func TestFindSharedIntroWindow(t *testing.T) {
	// 1. Short inputs
	if _, ok := FindSharedIntroWindow(makeDeterministicFrames(10, 1), makeDeterministicFrames(30, 2)); ok {
		t.Fatalf("expected no match for <15s input")
	}

	// 2. Shared 45s intro placed at [20, 65) in ep1 and [35, 80) in ep2 with small perturbation
	ep1 := makeDeterministicFrames(180, 11)
	ep2 := makeDeterministicFrames(180, 29)
	intro := makeDeterministicFrames(45, 99)
	copy(ep1[20:65], intro)
	for i := 0; i < 45; i++ {
		ep2[35+i] = AudioFeatureFrame{
			Energy:           intro[i].Energy + 0.005*math.Sin(float64(i)),
			ZeroCrossingRate: intro[i].ZeroCrossingRate + 0.003*math.Cos(float64(i)),
		}
	}

	win, ok := FindSharedIntroWindow(ep1, ep2)
	if !ok {
		t.Fatalf("expected shared intro window to be detected")
	}
	if win.StartA < 18 || win.StartA > 22 || win.EndA < 63 || win.EndA > 67 {
		t.Fatalf("unexpected ep1 intro window [%d, %d), want ~[20, 65)", win.StartA, win.EndA)
	}
	if win.StartB < 33 || win.StartB > 37 || win.EndB < 78 || win.EndB > 82 {
		t.Fatalf("unexpected ep2 intro window [%d, %d), want ~[35, 80)", win.StartB, win.EndB)
	}
	if win.Correlation < minIntroCorrelation {
		t.Fatalf("correlation = %.4f, want >= %.2f", win.Correlation, minIntroCorrelation)
	}

	// 3. Completely unrelated episodes -> no match
	u1 := makeDeterministicFrames(120, 3)
	u2 := makeDeterministicFrames(120, 77)
	if w, ok := FindSharedIntroWindow(u1, u2); ok {
		t.Fatalf("expected no match for unrelated episodes, got %+v", w)
	}

	// 4. Shared intro shorter than 15s (8s) -> no match
	s1 := makeDeterministicFrames(100, 5)
	s2 := makeDeterministicFrames(100, 61)
	shortIntro := makeDeterministicFrames(8, 42)
	copy(s1[10:18], shortIntro)
	copy(s2[25:33], shortIntro)
	if w, ok := FindSharedIntroWindow(s1, s2); ok {
		t.Fatalf("expected no match for 8s shared segment, got %+v", w)
	}

	// 5. Shared intro longer than maxIntroDurationSec (180s) -> clamped to <= 150s
	longIntro := makeDeterministicFrames(180, 123)
	l1 := append(makeDeterministicFrames(10, 1), longIntro...)
	l2 := append(makeDeterministicFrames(15, 2), longIntro...)
	winLong, ok := FindSharedIntroWindow(l1, l2)
	if !ok {
		t.Fatalf("expected long shared intro to be detected")
	}
	if dur := winLong.EndA - winLong.StartA; dur > maxIntroDurationSec || dur < minIntroDurationSec {
		t.Fatalf("expected clamped duration in [15, 150], got %d", dur)
	}
}

func TestParseBlackAndSilenceDetect(t *testing.T) {
	if _, ok := ParseBlackAndSilenceDetect("", 1000, 1240); ok {
		t.Fatalf("expected false for empty stderr")
	}

	// Standard blackdetect + EOF fade-to-black (should pick 1050.5, ignoring EOF at 1235.0 and short flash 0.2s)
	stderr := `
[blackdetect @ 0x55a1] black_start:10.000 black_end:10.200 black_duration:0.200
[blackdetect @ 0x55a1] black_start:50.500 black_end:52.100 black_duration:1.600
[blackdetect @ 0x55a1] black_start:235.000 black_end:239.500 black_duration:4.500
[silencedetect @ 0x55a2] silence_end: 80.000 | silence_duration: 2.000
`
	ts, ok := ParseBlackAndSilenceDetect(stderr, 1000.0, 1240.0)
	if !ok || math.Abs(ts-1050.5) > 0.01 {
		t.Fatalf("expected blackdetect credits start 1050.5, got ts=%.3f ok=%v", ts, ok)
	}

	// Fallback to silencedetect when no qualifying blackdetect exists
	silenceOnly := `
[silencedetect @ 0x55a2] silence_start: 100.000
[silencedetect @ 0x55a2] silence_end: 102.500 | silence_duration: 2.500
`
	ts2, ok2 := ParseBlackAndSilenceDetect(silenceOnly, 1000.0, 1240.0)
	if !ok2 || math.Abs(ts2-1100.0) > 0.01 {
		t.Fatalf("expected silencedetect credits start 1100.0, got ts=%.3f ok=%v", ts2, ok2)
	}

	// Unrelated stderr
	if _, ok := ParseBlackAndSilenceDetect("frame=100 fps=50 q=0.0", 1000.0, 1240.0); ok {
		t.Fatalf("expected false for unrelated stderr")
	}
}

func TestMergeAutoMarkersAndHasIntroMarkers(t *testing.T) {
	existing := []sqlite.ChapterRecord{
		{StartPositionTicks: 0, Name: "Cold Open"},
		{StartPositionTicks: 600 * introTicksPerSecond, Name: "Act 2"},
	}
	if HasIntroMarkers(existing) {
		t.Fatalf("expected HasIntroMarkers == false")
	}

	merged := MergeAutoMarkers(existing, 30, 75, 1180)
	if len(merged) != 5 {
		t.Fatalf("expected 5 chapters, got %d: %+v", len(merged), merged)
	}
	if !HasIntroMarkers(merged) {
		t.Fatalf("expected HasIntroMarkers == true after merge")
	}
	// Verify chronological sorting and preserved non-auto chapters
	if merged[0].Name != "Cold Open" ||
		merged[1].MarkerType != "IntroStart" || merged[1].StartPositionTicks != 30*introTicksPerSecond ||
		merged[2].MarkerType != "IntroEnd" || merged[2].StartPositionTicks != 75*introTicksPerSecond ||
		merged[3].Name != "Act 2" ||
		merged[4].MarkerType != "CreditsStart" || merged[4].StartPositionTicks != 1180*introTicksPerSecond {
		t.Fatalf("unexpected merged chapters: %+v", merged)
	}

	// Re-merging with credits=0 preserves existing CreditsStart
	remerged := MergeAutoMarkers(merged, 32, 77, 0)
	if len(remerged) != 5 || remerged[4].MarkerType != "CreditsStart" {
		t.Fatalf("expected existing CreditsStart preserved, got %+v", remerged)
	}
}

func TestIntroDetector_SeasonAndAllSeriesMarkers(t *testing.T) {
	tmpDir := t.TempDir()
	st, err := sqlite.Open(filepath.Join(tmpDir, "intro.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()

	repo := sqlite.NewLibraryRepo(st)
	ctx := context.Background()

	lib, err := repo.CreateLibrary(ctx, "TV", "tvshows", []string{tmpDir})
	if err != nil {
		t.Fatal(err)
	}

	// Nil detector / empty season edge cases
	var nilDet *IntroDetector
	if n, err := nilDet.DetectSeasonMarkers(ctx, "s1"); err != nil || n != 0 {
		t.Fatalf("nil DetectSeasonMarkers = (%d, %v), want (0, nil)", n, err)
	}
	var nilPct float64
	if n, err := nilDet.DetectAllSeriesMarkers(ctx, func(p float64) { nilPct = p }); err != nil || n != 0 || nilPct != 100 {
		t.Fatalf("nil DetectAllSeriesMarkers = (%d, %v, pct=%.1f)", n, err, nilPct)
	}

	det := NewIntroDetector(repo, "")
	if n, err := det.DetectAllSeriesMarkers(ctx, func(p float64) { nilPct = p }); err != nil || n != 0 || nilPct != 100 {
		t.Fatalf("empty DB DetectAllSeriesMarkers = (%d, %v, pct=%.1f)", n, err, nilPct)
	}
	if n, err := det.DetectSeasonMarkers(ctx, ""); err != nil || n != 0 {
		t.Fatalf("empty seasonID = (%d, %v), want (0, nil)", n, err)
	}

	// Create Series + 2 Seasons:
	// Season 1: 3 local episodes (Ep1 & Ep2 unmarked with existing chapter; Ep3 already has IntroStart/IntroEnd) + 1 STRM (ignored)
	// Season 2: only 1 local episode (skipped, < 2 local episodes)
	series := &sqlite.ItemRecord{LibraryID: lib.ID, Type: "Series", IsFolder: true, Name: "Test Show"}
	if err := repo.UpsertItem(ctx, series); err != nil {
		t.Fatal(err)
	}
	season1 := &sqlite.ItemRecord{LibraryID: lib.ID, ParentID: series.ID, SeriesID: series.ID, Type: "Season", IsFolder: true, Name: "Season 1"}
	if err := repo.UpsertItem(ctx, season1); err != nil {
		t.Fatal(err)
	}
	season2 := &sqlite.ItemRecord{LibraryID: lib.ID, ParentID: series.ID, SeriesID: series.ID, Type: "Season", IsFolder: true, Name: "Season 2"}
	if err := repo.UpsertItem(ctx, season2); err != nil {
		t.Fatal(err)
	}

	rt := int64(1300) * introTicksPerSecond // 21m40s
	ep1Path := filepath.Join(tmpDir, "s01e01.mkv")
	ep2Path := filepath.Join(tmpDir, "s01e02.mkv")
	ep3Path := filepath.Join(tmpDir, "s01e03.mkv")
	epStrmPath := filepath.Join(tmpDir, "s01e04.strm")
	epS2Path := filepath.Join(tmpDir, "s02e01.mkv")
	for _, p := range []string{ep1Path, ep2Path, ep3Path, epStrmPath, epS2Path} {
		if err := os.WriteFile(p, []byte("vid"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ep1 := &sqlite.ItemRecord{
		LibraryID: lib.ID, ParentID: season1.ID, SeriesID: series.ID, SeasonID: season1.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep 1", Path: ep1Path, RuntimeTicks: &rt,
		Extra: sqlite.ItemExtra{
			Chapters: []sqlite.ChapterRecord{{StartPositionTicks: 0, Name: "Cold Open"}},
		},
	}
	ep2 := &sqlite.ItemRecord{
		LibraryID: lib.ID, ParentID: season1.ID, SeriesID: series.ID, SeasonID: season1.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep 2", Path: ep2Path, RuntimeTicks: &rt,
		Extra: sqlite.ItemExtra{
			Chapters: []sqlite.ChapterRecord{{StartPositionTicks: 500 * introTicksPerSecond, Name: "Midpoint"}},
		},
	}
	ep3 := &sqlite.ItemRecord{
		LibraryID: lib.ID, ParentID: season1.ID, SeriesID: series.ID, SeasonID: season1.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep 3", Path: ep3Path, RuntimeTicks: &rt,
		Extra: sqlite.ItemExtra{
			Chapters: []sqlite.ChapterRecord{
				{StartPositionTicks: 10 * introTicksPerSecond, Name: "Existing Intro", MarkerType: "IntroStart"},
				{StartPositionTicks: 55 * introTicksPerSecond, Name: "Existing Main", MarkerType: "IntroEnd"},
			},
		},
	}
	epStrm := &sqlite.ItemRecord{
		LibraryID: lib.ID, ParentID: season1.ID, SeriesID: series.ID, SeasonID: season1.ID,
		Type: "Episode", MediaType: "Video", IsStrm: true, Name: "Ep 4 STRM", Path: epStrmPath, RuntimeTicks: &rt,
	}
	epS2 := &sqlite.ItemRecord{
		LibraryID: lib.ID, ParentID: season2.ID, SeriesID: series.ID, SeasonID: season2.ID,
		Type: "Episode", MediaType: "Video", Name: "S2 Ep 1", Path: epS2Path, RuntimeTicks: &rt,
	}
	for _, rec := range []*sqlite.ItemRecord{ep1, ep2, ep3, epStrm, epS2} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	// Build deterministic synthetic fingerprints with a shared 40s intro.
	sharedIntro := makeDeterministicFrames(40, 777)
	fp1 := makeDeterministicFrames(180, 10)
	copy(fp1[15:55], sharedIntro)
	fp2 := makeDeterministicFrames(180, 20)
	copy(fp2[25:65], sharedIntro)
	fp3 := makeDeterministicFrames(180, 30)
	copy(fp3[10:50], sharedIntro)

	det.extractFingerprintFn = func(_ context.Context, mediaPath string) ([]AudioFeatureFrame, error) {
		switch mediaPath {
		case ep1Path:
			return fp1, nil
		case ep2Path:
			return fp2, nil
		case ep3Path:
			return fp3, nil
		default:
			return nil, nil
		}
	}
	det.detectCreditsFn = func(_ context.Context, _ string, durationSec float64) (float64, bool, error) {
		return durationSec - 90.0, true, nil
	}

	var progressCalls []float64
	updated, err := det.DetectAllSeriesMarkers(ctx, func(pct float64) {
		progressCalls = append(progressCalls, pct)
	})
	if err != nil {
		t.Fatalf("DetectAllSeriesMarkers error: %v", err)
	}
	if updated != 2 {
		t.Fatalf("expected 2 episodes updated (ep1 & ep2; ep3 skipped, s2 skipped), got %d", updated)
	}
	if len(progressCalls) != 2 || progressCalls[len(progressCalls)-1] != 100.0 {
		t.Fatalf("unexpected progress reports: %v", progressCalls)
	}

	// Verify Ep1 preserved "Cold Open" and gained IntroStart (~15s), IntroEnd (~55s), CreditsStart (1210s)
	got1, err := repo.GetItemRecordByID(ctx, ep1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got1.Extra.Chapters) != 4 || !HasIntroMarkers(got1.Extra.Chapters) {
		t.Fatalf("unexpected ep1 chapters: %+v", got1.Extra.Chapters)
	}
	if got1.Extra.Chapters[0].Name != "Cold Open" || got1.Extra.Chapters[3].MarkerType != "CreditsStart" {
		t.Fatalf("ep1 non-auto chapter or credits marker missing: %+v", got1.Extra.Chapters)
	}

	// Verify Ep2 preserved "Midpoint"
	got2, err := repo.GetItemRecordByID(ctx, ep2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got2.Extra.Chapters) != 4 || !HasIntroMarkers(got2.Extra.Chapters) {
		t.Fatalf("unexpected ep2 chapters: %+v", got2.Extra.Chapters)
	}

	// Verify Ep3 was skipped and its original markers remained untouched
	got3, err := repo.GetItemRecordByID(ctx, ep3.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got3.Extra.Chapters) != 2 || got3.Extra.Chapters[0].Name != "Existing Intro" {
		t.Fatalf("ep3 should have been skipped untouched, got: %+v", got3.Extra.Chapters)
	}

	// Re-running DetectSeasonMarkers on season1 now should skip all and update 0
	n2, err := det.DetectSeasonMarkers(ctx, season1.ID)
	if err != nil || n2 != 0 {
		t.Fatalf("re-run DetectSeasonMarkers = (%d, %v), want (0, nil)", n2, err)
	}

	// Cancelled context returns context.Canceled
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := det.DetectSeasonMarkers(cCtx, season1.ID); err == nil {
		t.Fatalf("expected error for cancelled context")
	}
	if _, err := det.DetectAllSeriesMarkers(cCtx, nil); err == nil {
		t.Fatalf("expected error for cancelled context")
	}
}

func TestIntroDetector_FFmpegHelpersWithFakeBinary(t *testing.T) {
	tmpDir := t.TempDir()
	fakeFFmpeg := filepath.Join(tmpDir, "fake-ffmpeg.sh")
	argsLog := filepath.Join(tmpDir, "ffmpeg-args.log")
	// Script records args, outputs 2 seconds of non-zero s16le PCM when asked for s16le, or blackdetect stderr otherwise.
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + argsLog + `"
for arg in "$@"; do
  if [ "$arg" = "s16le" ]; then
    head -c 32000 /dev/urandom
    exit 0
  fi
done
echo "[blackdetect @ 0x1] black_start:45.000 black_end:47.000 black_duration:2.000" >&2
exit 0
`
	if err := os.WriteFile(fakeFFmpeg, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	det := NewIntroDetector(nil, fakeFFmpeg)
	ctx := context.Background()

	frames, err := det.extractAudioFingerprint(ctx, "/fake/video.mkv")
	if err != nil {
		t.Fatalf("extractAudioFingerprint error: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("expected 2 frames from 32000 bytes of 8kHz s16le PCM, got %d", len(frames))
	}

	cs, ok, err := det.detectCreditsStart(ctx, "/fake/video.mkv", 1200)
	if err != nil || !ok {
		t.Fatalf("detectCreditsStart = (%.2f, %v, %v)", cs, ok, err)
	}
	// seekOffset = 1200 - 240 = 960; 960 + 45 = 1005
	if math.Abs(cs-1005.0) > 0.01 {
		t.Fatalf("expected credits start 1005.0, got %.3f", cs)
	}
	rawArgs, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "-nostdin") || !strings.Contains(lines[1], "-nostdin") {
		t.Fatalf("expected -nostdin in both ffmpeg invocations, got:\n%s", string(rawArgs))
	}
	for idx, line := range lines {
		wlPos := strings.Index(line, "-protocol_whitelist file,pipe")
		inPos := strings.Index(line, " -i ")
		if wlPos < 0 || inPos < 0 || wlPos > inPos {
			t.Fatalf("ffmpeg invocation %d missing -protocol_whitelist file,pipe before -i: %s", idx, line)
		}
	}

	// Short duration <= 60s skips credits detection
	if _, ok, err := det.detectCreditsStart(ctx, "/fake/short.mkv", 45); err != nil || ok {
		t.Fatalf("expected short video credits detection skipped, got ok=%v err=%v", ok, err)
	}

	// Non-existent binary returns error from both FFmpeg helpers
	badDet := NewIntroDetector(nil, filepath.Join(tmpDir, "missing-ffmpeg"))
	if _, err := badDet.extractAudioFingerprint(ctx, "/fake/video.mkv"); err == nil {
		t.Fatalf("expected error from missing ffmpeg in extractAudioFingerprint")
	}
	if _, _, err := badDet.detectCreditsStart(ctx, "/fake/video.mkv", 1200); err == nil {
		t.Fatalf("expected error from missing ffmpeg in detectCreditsStart")
	}

	// Helper edge cases: isLocalVideoEpisode, episodeDurationSec, limitedWriter
	if isLocalVideoEpisode(nil) || isLocalVideoEpisode(&sqlite.ItemRecord{Path: ""}) || isLocalVideoEpisode(&sqlite.ItemRecord{Path: "https://example.com/a.mkv"}) {
		t.Fatalf("expected non-local or empty path to be rejected")
	}
	if episodeDurationSec(nil) != 0 || episodeDurationSec(&sqlite.ItemRecord{}) != 0 {
		t.Fatalf("expected 0 duration for nil/unset RuntimeTicks")
	}
	var sink []byte
	lw := &limitedWriter{w: &sliceWriter{dst: &sink}, remaining: 4}
	if n, err := lw.Write([]byte("abcdef")); err != nil || n != 6 {
		t.Fatalf("limitedWriter write 1 = (%d, %v)", n, err)
	}
	if n, err := lw.Write([]byte("gh")); err != nil || n != 2 {
		t.Fatalf("limitedWriter write 2 = (%d, %v)", n, err)
	}
	if string(sink) != "abcd" {
		t.Fatalf("limitedWriter captured %q, want abcd", string(sink))
	}
}

func TestIntroDetector_PreservesMarkersAndRefetchesBeforeUpsert(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	store, err := sqlite.Open(filepath.Join(tmpDir, "intro_preserve.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()

	repo := sqlite.NewLibraryRepo(store)
	det := NewIntroDetector(repo, "ffmpeg")

	lib, err := repo.CreateLibrary(ctx, "TV", "tvshows", []string{tmpDir})
	if err != nil {
		t.Fatal(err)
	}
	series := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: lib.ID, Type: "Series", Name: "Show", IsFolder: true}
	season := &sqlite.ItemRecord{ID: guid.New(), LibraryID: lib.ID, ParentID: series.ID, SeriesID: series.ID, Type: "Season", Name: "S1", IsFolder: true}
	rt := int64(1300) * introTicksPerSecond

	ep1Path := filepath.Join(tmpDir, "s01e01.mkv")
	ep2Path := filepath.Join(tmpDir, "s01e02.mkv")
	ep3Path := filepath.Join(tmpDir, "s01e03.mkv")
	for _, p := range []string{ep1Path, ep2Path, ep3Path} {
		_ = os.WriteFile(p, []byte("vid"), 0o600)
	}

	// ep1 has existing CreditsStart -> creditsFn must NOT run for ep1 and CreditsStart must be preserved
	ep1 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep1", Path: ep1Path, RuntimeTicks: &rt,
		Extra: sqlite.ItemExtra{
			Chapters: []sqlite.ChapterRecord{
				{StartPositionTicks: 1150 * introTicksPerSecond, Name: "Manual Credits", MarkerType: "CreditsStart"},
			},
		},
	}
	// ep2 has partial IntroStart only -> must NOT overwrite partial intro markers, but still detect credits
	ep2 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep2", Path: ep2Path, RuntimeTicks: &rt,
		Extra: sqlite.ItemExtra{
			Chapters: []sqlite.ChapterRecord{
				{StartPositionTicks: 12 * introTicksPerSecond, Name: "Manual IntroStart", MarkerType: "IntroStart"},
			},
		},
	}
	// ep3 has no markers initially, but during credits detection another writer adds a custom chapter + Overview
	ep3 := &sqlite.ItemRecord{
		ID: guid.New(), LibraryID: lib.ID, ParentID: season.ID, SeriesID: series.ID, SeasonID: season.ID,
		Type: "Episode", MediaType: "Video", Name: "Ep3", Path: ep3Path, RuntimeTicks: &rt,
	}
	for _, rec := range []*sqlite.ItemRecord{series, season, ep1, ep2, ep3} {
		if err := repo.UpsertItem(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	sharedIntro := makeDeterministicFrames(40, 999)
	fp1 := makeDeterministicFrames(180, 11)
	copy(fp1[15:55], sharedIntro)
	fp2 := makeDeterministicFrames(180, 22)
	copy(fp2[20:60], sharedIntro)
	fp3 := makeDeterministicFrames(180, 33)
	copy(fp3[25:65], sharedIntro)

	det.extractFingerprintFn = func(_ context.Context, mediaPath string) ([]AudioFeatureFrame, error) {
		switch mediaPath {
		case ep1Path:
			return fp1, nil
		case ep2Path:
			return fp2, nil
		case ep3Path:
			return fp3, nil
		default:
			return nil, nil
		}
	}
	creditsCalledFor := map[string]bool{}
	det.detectCreditsFn = func(c context.Context, mediaPath string, durationSec float64) (float64, bool, error) {
		creditsCalledFor[mediaPath] = true
		if mediaPath == ep3Path {
			// Simulate concurrent update to ep3 before UpsertItem (adds custom chapter + Overview + CreditsStart)
			cur, err := repo.GetItemRecordByID(c, ep3.ID)
			if err == nil && cur != nil {
				cur.Extra.Overview = "Concurrent Metadata Update"
				cur.Extra.Chapters = append(cur.Extra.Chapters,
					sqlite.ChapterRecord{StartPositionTicks: 500 * introTicksPerSecond, Name: "Concurrent Chapter"},
					sqlite.ChapterRecord{StartPositionTicks: 1180 * introTicksPerSecond, Name: "Concurrent Credits", MarkerType: "CreditsStart"},
				)
				_ = repo.UpsertItem(c, cur)
			}
		}
		return durationSec - 60.0, true, nil
	}

	n, err := det.DetectSeasonMarkers(ctx, season.ID)
	if err != nil {
		t.Fatalf("DetectSeasonMarkers error: %v", err)
	}
	if n != 3 {
		t.Fatalf("expected 3 episodes updated, got %d", n)
	}
	if creditsCalledFor[ep1Path] {
		t.Fatalf("creditsFn must not be called when CreditsStart already exists on ep1")
	}

	got1, _ := repo.GetItemRecordByID(ctx, ep1.ID)
	if !HasIntroMarkers(got1.Extra.Chapters) || !hasCreditsMarker(got1.Extra.Chapters) {
		t.Fatalf("ep1 missing expected markers: %+v", got1.Extra.Chapters)
	}
	for _, ch := range got1.Extra.Chapters {
		if ch.MarkerType == "CreditsStart" && ch.Name != "Manual Credits" {
			t.Fatalf("ep1 existing CreditsStart was overwritten: %+v", ch)
		}
	}

	got2, _ := repo.GetItemRecordByID(ctx, ep2.ID)
	if HasIntroMarkers(got2.Extra.Chapters) {
		t.Fatalf("ep2 partial IntroStart should not have been overwritten with auto intro: %+v", got2.Extra.Chapters)
	}
	if !hasCreditsMarker(got2.Extra.Chapters) {
		t.Fatalf("ep2 should have gained CreditsStart: %+v", got2.Extra.Chapters)
	}

	got3, _ := repo.GetItemRecordByID(ctx, ep3.ID)
	if got3.Extra.Overview != "Concurrent Metadata Update" {
		t.Fatalf("ep3 concurrent Overview lost due to stale write: %q", got3.Extra.Overview)
	}
	foundConcurrentCh := false
	for _, ch := range got3.Extra.Chapters {
		if ch.Name == "Concurrent Chapter" {
			foundConcurrentCh = true
		}
		if ch.MarkerType == "CreditsStart" && ch.Name != "Concurrent Credits" {
			t.Fatalf("ep3 concurrent CreditsStart was overwritten: %+v", ch)
		}
	}
	if !foundConcurrentCh || !HasIntroMarkers(got3.Extra.Chapters) {
		t.Fatalf("ep3 chapters did not merge cleanly with concurrent updates: %+v", got3.Extra.Chapters)
	}
}

type sliceWriter struct {
	dst *[]byte
}

func (s *sliceWriter) Write(p []byte) (int, error) {
	*s.dst = append(*s.dst, p...)
	return len(p), nil
}
