package scanner

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ambra-media/ambra/internal/pkg/guid"
	"github.com/ambra-media/ambra/internal/store/sqlite"
)

const (
	introScanWindowSec   = 300 // analyze first 5 minutes for intro fingerprint
	introSampleRate      = 8000
	minIntroDurationSec  = 15
	maxIntroDurationSec  = 150
	minIntroCorrelation  = 0.78
	creditsTailWindowSec = 240 // analyze last 4 minutes for credits detection
	creditsMinEOFMargin  = 10.0
	introTicksPerSecond  = int64(10_000_000)
	ffmpegIntroTimeout   = 60 * time.Second
	maxPCMReadBytes      = introScanWindowSec*introSampleRate*2 + 16384
	maxFFmpegStderrBytes = 2 << 20 // 2 MiB
)

// AudioFeatureFrame holds per-second acoustic features extracted from 8kHz mono s16le PCM audio.
type AudioFeatureFrame struct {
	Energy           float64 // RMS energy in [0, 1]
	ZeroCrossingRate float64 // normalized zero-crossing rate in [0, 1]
}

// IntroWindow represents a detected shared intro span (in seconds) between two episodes.
type IntroWindow struct {
	StartA      int
	EndA        int
	StartB      int
	EndB        int
	Correlation float64
}

// IntroDetector automatically detects TV episode IntroStart, IntroEnd, and CreditsStart markers
// using pure-Go acoustic fingerprint cross-correlation and FFmpeg blackdetect/silencedetect.
type IntroDetector struct {
	libRepo    *sqlite.LibraryRepo
	ffmpegPath string

	// Injectable hooks for unit tests without real media files.
	extractFingerprintFn func(ctx context.Context, mediaPath string) ([]AudioFeatureFrame, error)
	detectCreditsFn      func(ctx context.Context, mediaPath string, durationSec float64) (float64, bool, error)
}

// NewIntroDetector creates a new IntroDetector backed by the given LibraryRepo and FFmpeg binary.
func NewIntroDetector(libRepo *sqlite.LibraryRepo, ffmpegPath string) *IntroDetector {
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	d := &IntroDetector{
		libRepo:    libRepo,
		ffmpegPath: ffmpegPath,
	}
	d.extractFingerprintFn = d.extractAudioFingerprint
	d.detectCreditsFn = d.detectCreditsStart
	return d
}

// DetectSeasonMarkers analyzes all local video episodes in a season, cross-correlates pairs to find
// shared intro windows, detects credits start in the tail, and persists IntroStart/IntroEnd/CreditsStart
// chapter markers while preserving existing non-auto chapters and skipping already-marked episodes.
// Returns the number of episodes updated.
func (d *IntroDetector) DetectSeasonMarkers(ctx context.Context, seasonID string) (int, error) {
	if d == nil || d.libRepo == nil {
		return 0, nil
	}
	seasonID = guid.Normalize(seasonID)
	if seasonID == "" {
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	epDTOs, _, err := d.libRepo.QueryItems(ctx, sqlite.ItemFilter{
		SeasonID:         seasonID,
		IncludeItemTypes: []string{"Episode"},
		Recursive:        true,
		Limit:            500,
	})
	if err != nil {
		return 0, fmt.Errorf("query season episodes: %w", err)
	}

	type safeEpisode struct {
		rec      *sqlite.ItemRecord
		safePath string
	}
	libRootsCache := make(map[string][]string)
	var episodes []safeEpisode
	hasUnmarked := false
	for _, ep := range epDTOs {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		rec, recErr := d.libRepo.GetItemRecordByID(ctx, ep.Id)
		if recErr != nil || rec == nil {
			continue
		}
		safePath, ok := d.resolveSafeEpisodePath(ctx, rec, libRootsCache)
		if !ok {
			continue
		}
		episodes = append(episodes, safeEpisode{rec: rec, safePath: safePath})
		if !HasIntroMarkers(rec.Extra.Chapters) {
			hasUnmarked = true
		}
	}

	if len(episodes) < 2 || !hasUnmarked {
		return 0, nil
	}

	extractFn := d.extractFingerprintFn
	if extractFn == nil {
		extractFn = d.extractAudioFingerprint
	}
	creditsFn := d.detectCreditsFn
	if creditsFn == nil {
		creditsFn = d.detectCreditsStart
	}

	// Extract acoustic fingerprints for all local episodes in the season.
	fingerprints := make([][]AudioFeatureFrame, len(episodes))
	for i, ep := range episodes {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		fp, fpErr := extractFn(ctx, ep.safePath)
		if fpErr != nil {
			slog.Debug("intro detector: fingerprint extraction failed", "item_id", ep.rec.ID, "error", fpErr)
			continue
		}
		fingerprints[i] = fp
	}

	type detectedIntro struct {
		startSec int
		endSec   int
		score    float64
		found    bool
	}
	bestIntro := make([]detectedIntro, len(episodes))

	// Cross-correlate episode pairs to locate shared intro spans.
	// Compare each episode with up to 4 neighboring episodes to keep large seasons fast.
	for i := 0; i < len(episodes); i++ {
		if len(fingerprints[i]) < minIntroDurationSec {
			continue
		}
		maxJ := len(episodes)
		if maxJ > i+5 {
			maxJ = i + 5
		}
		for j := i + 1; j < maxJ; j++ {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if len(fingerprints[j]) < minIntroDurationSec {
				continue
			}
			win, ok := FindSharedIntroWindow(fingerprints[i], fingerprints[j])
			if !ok {
				continue
			}
			score := float64(win.EndA-win.StartA) * win.Correlation
			if !bestIntro[i].found || score > bestIntro[i].score {
				bestIntro[i] = detectedIntro{
					startSec: win.StartA,
					endSec:   win.EndA,
					score:    score,
					found:    true,
				}
			}
			if !bestIntro[j].found || score > bestIntro[j].score {
				bestIntro[j] = detectedIntro{
					startSec: win.StartB,
					endSec:   win.EndB,
					score:    score,
					found:    true,
				}
			}
		}
	}

	updated := 0
	for i, ep := range episodes {
		if err := ctx.Err(); err != nil {
			return updated, err
		}
		if HasIntroMarkers(ep.rec.Extra.Chapters) {
			continue
		}

		introStart := 0.0
		introEnd := 0.0
		hasIntro := false
		if bestIntro[i].found && !hasAnyIntroMarker(ep.rec.Extra.Chapters) {
			introStart = float64(bestIntro[i].startSec)
			introEnd = float64(bestIntro[i].endSec)
			hasIntro = true
		}

		creditsStart := 0.0
		hasCredits := false
		durSec := episodeDurationSec(ep.rec)
		if !hasCreditsMarker(ep.rec.Extra.Chapters) && durSec > 60 {
			if cs, ok, cErr := creditsFn(ctx, ep.safePath, durSec); cErr == nil && ok {
				creditsStart = cs
				hasCredits = true
			}
		}

		if !hasIntro && !hasCredits {
			continue
		}

		latest, fetchErr := d.libRepo.GetItemRecordByID(ctx, ep.rec.ID)
		if fetchErr != nil || latest == nil {
			continue
		}
		if HasIntroMarkers(latest.Extra.Chapters) {
			continue
		}
		if hasAnyIntroMarker(latest.Extra.Chapters) {
			introStart = 0
			introEnd = 0
			hasIntro = false
		}
		if hasCreditsMarker(latest.Extra.Chapters) {
			creditsStart = 0
			hasCredits = false
		}
		if !hasIntro && !hasCredits {
			continue
		}

		merged := MergeAutoMarkers(latest.Extra.Chapters, introStart, introEnd, creditsStart)
		epCopy := *latest
		epCopy.Extra.Chapters = merged
		if upErr := d.libRepo.UpsertItem(ctx, &epCopy); upErr != nil {
			return updated, fmt.Errorf("persist chapter markers for %s: %w", ep.rec.ID, upErr)
		}
		updated++
	}

	return updated, nil
}

// DetectAllSeriesMarkers iterates over all TV seasons in the library, runs DetectSeasonMarkers
// on each, and reports progress in [0, 100] via reportProgress (if non-nil).
func (d *IntroDetector) DetectAllSeriesMarkers(ctx context.Context, reportProgress func(float64)) (int, error) {
	if d == nil || d.libRepo == nil {
		if reportProgress != nil {
			reportProgress(100)
		}
		return 0, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	seasons, _, err := d.libRepo.QueryItems(ctx, sqlite.ItemFilter{
		IncludeItemTypes: []string{"Season"},
		Recursive:        true,
		Limit:            10000,
	})
	if err != nil {
		return 0, fmt.Errorf("query seasons: %w", err)
	}
	if len(seasons) == 0 {
		if reportProgress != nil {
			reportProgress(100)
		}
		return 0, nil
	}

	totalUpdated := 0
	for i, s := range seasons {
		if err := ctx.Err(); err != nil {
			return totalUpdated, err
		}
		n, sErr := d.DetectSeasonMarkers(ctx, s.Id)
		if sErr != nil {
			if ctx.Err() != nil {
				return totalUpdated, ctx.Err()
			}
			slog.Warn("intro detector: season detection failed", "season_id", s.Id, "error", sErr)
		}
		totalUpdated += n
		if reportProgress != nil {
			pct := float64(i+1) * 100.0 / float64(len(seasons))
			reportProgress(pct)
		}
	}
	return totalUpdated, nil
}

func isLocalVideoEpisode(rec *sqlite.ItemRecord) bool {
	if rec == nil || rec.IsStrm {
		return false
	}
	p := strings.TrimSpace(rec.Path)
	if p == "" {
		return false
	}
	lower := strings.ToLower(p)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.Contains(lower, "://") {
		return false
	}
	if strings.EqualFold(filepath.Ext(p), ".strm") {
		return false
	}
	return true
}

func (d *IntroDetector) resolveSafeEpisodePath(ctx context.Context, rec *sqlite.ItemRecord, libRootsCache map[string][]string) (string, bool) {
	if !isLocalVideoEpisode(rec) {
		return "", false
	}
	cleanPath := filepath.Clean(strings.TrimSpace(rec.Path))
	realPath, err := filepath.EvalSymlinks(cleanPath)
	if err != nil {
		return "", false
	}
	if strings.EqualFold(filepath.Ext(realPath), ".strm") {
		return "", false
	}
	fi, err := os.Lstat(realPath)
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	if d == nil || d.libRepo == nil {
		return "", false
	}
	libID := guid.Normalize(rec.LibraryID)
	if libID == "" {
		return "", false
	}
	roots, cached := libRootsCache[libID]
	if !cached {
		if lib, lErr := d.libRepo.GetLibrary(ctx, libID); lErr == nil && lib != nil {
			roots = lib.Paths
		}
		libRootsCache[libID] = roots
	}
	if len(roots) == 0 || !isPathWithinAnyLibraryRoot(roots, realPath) {
		return "", false
	}
	return realPath, true
}

func episodeDurationSec(rec *sqlite.ItemRecord) float64 {
	if rec == nil || rec.RuntimeTicks == nil || *rec.RuntimeTicks <= 0 {
		return 0
	}
	return float64(*rec.RuntimeTicks) / float64(introTicksPerSecond)
}

// HasIntroMarkers reports whether chapters already contain both IntroStart and IntroEnd markers.
func HasIntroMarkers(chapters []sqlite.ChapterRecord) bool {
	hasStart := false
	hasEnd := false
	for _, ch := range chapters {
		switch strings.TrimSpace(ch.MarkerType) {
		case "IntroStart":
			hasStart = true
		case "IntroEnd":
			hasEnd = true
		}
	}
	return hasStart && hasEnd
}

func hasAnyIntroMarker(chapters []sqlite.ChapterRecord) bool {
	for _, ch := range chapters {
		switch strings.TrimSpace(ch.MarkerType) {
		case "IntroStart", "IntroEnd":
			return true
		}
	}
	return false
}

func hasCreditsMarker(chapters []sqlite.ChapterRecord) bool {
	for _, ch := range chapters {
		if strings.TrimSpace(ch.MarkerType) == "CreditsStart" {
			return true
		}
	}
	return false
}

// MergeAutoMarkers merges detected IntroStart/IntroEnd/CreditsStart markers with existing chapters,
// preserving all non-auto chapters (and preserving any existing CreditsStart when creditsStartSec <= 0).
func MergeAutoMarkers(existing []sqlite.ChapterRecord, introStartSec, introEndSec, creditsStartSec float64) []sqlite.ChapterRecord {
	hasIntro := introEndSec > introStartSec && introStartSec >= 0
	hasCredits := creditsStartSec > 0

	out := make([]sqlite.ChapterRecord, 0, len(existing)+3)
	for _, ch := range existing {
		mt := strings.TrimSpace(ch.MarkerType)
		if hasIntro && (mt == "IntroStart" || mt == "IntroEnd") {
			continue
		}
		if hasCredits && mt == "CreditsStart" {
			continue
		}
		out = append(out, ch)
	}

	if hasIntro {
		out = append(out,
			sqlite.ChapterRecord{
				StartPositionTicks: int64(math.Round(introStartSec * float64(introTicksPerSecond))),
				Name:               "Intro",
				MarkerType:         "IntroStart",
			},
			sqlite.ChapterRecord{
				StartPositionTicks: int64(math.Round(introEndSec * float64(introTicksPerSecond))),
				Name:               "Main",
				MarkerType:         "IntroEnd",
			},
		)
	}
	if hasCredits {
		out = append(out, sqlite.ChapterRecord{
			StartPositionTicks: int64(math.Round(creditsStartSec * float64(introTicksPerSecond))),
			Name:               "Credits",
			MarkerType:         "CreditsStart",
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		return out[i].StartPositionTicks < out[j].StartPositionTicks
	})
	return out
}

// ComputeAudioFeatures computes 1-second RMS energy and zero-crossing-rate feature frames
// from signed 16-bit little-endian mono PCM audio bytes.
func ComputeAudioFeatures(pcm []byte, sampleRate int) []AudioFeatureFrame {
	if sampleRate <= 0 {
		sampleRate = introSampleRate
	}
	totalSamples := len(pcm) / 2
	if totalSamples == 0 {
		return nil
	}
	minSamples := sampleRate / 2
	if minSamples < 2 {
		minSamples = 2
	}

	numFrames := (totalSamples + sampleRate - 1) / sampleRate
	frames := make([]AudioFeatureFrame, 0, numFrames)

	for start := 0; start < totalSamples; start += sampleRate {
		end := start + sampleRate
		if end > totalSamples {
			end = totalSamples
		}
		n := end - start
		if n < minSamples {
			break
		}

		var sumSq float64
		var zeroCrossings int
		var prev float64
		for i := start; i < end; i++ {
			raw := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
			s := float64(raw) / 32768.0
			sumSq += s * s
			if i > start {
				if (prev >= 0 && s < 0) || (prev < 0 && s >= 0) {
					zeroCrossings++
				}
			}
			prev = s
		}
		rms := math.Sqrt(sumSq / float64(n))
		zcr := float64(zeroCrossings) / float64(n-1)
		frames = append(frames, AudioFeatureFrame{
			Energy:           rms,
			ZeroCrossingRate: zcr,
		})
	}
	return frames
}

// NormalizedFeatureCorrelation computes the combined normalized Pearson correlation
// over Energy (70%) and ZeroCrossingRate (30%) for two equal-length feature slices.
// Returns 0 for near-silent or zero-variance windows.
func NormalizedFeatureCorrelation(a, b []AudioFeatureFrame) float64 {
	n := len(a)
	if n == 0 || n != len(b) {
		return 0
	}

	var sumAE, sumBE, sumAE2, sumBE2, sumABE float64
	var sumAZ, sumBZ, sumAZ2, sumBZ2, sumABZ float64
	for i := 0; i < n; i++ {
		ae, be := a[i].Energy, b[i].Energy
		sumAE += ae
		sumBE += be
		sumAE2 += ae * ae
		sumBE2 += be * be
		sumABE += ae * be

		az, bz := a[i].ZeroCrossingRate, b[i].ZeroCrossingRate
		sumAZ += az
		sumBZ += bz
		sumAZ2 += az * az
		sumBZ2 += bz * bz
		sumABZ += az * bz
	}

	nf := float64(n)
	// Reject near-silent windows so two quiet sections do not falsely match.
	if sumAE/nf < 0.005 || sumBE/nf < 0.005 {
		return 0
	}

	rE, okE := pearsonFromSums(nf, sumAE, sumBE, sumAE2, sumBE2, sumABE)
	rZ, okZ := pearsonFromSums(nf, sumAZ, sumBZ, sumAZ2, sumBZ2, sumABZ)
	switch {
	case okE && okZ:
		return 0.7*rE + 0.3*rZ
	case okE:
		return rE
	case okZ:
		return rZ
	default:
		return 0
	}
}

func pearsonFromSums(n, sumA, sumB, sumA2, sumB2, sumAB float64) (float64, bool) {
	if n < 2 {
		return 0, false
	}
	varA := sumA2 - (sumA*sumA)/n
	varB := sumB2 - (sumB*sumB)/n
	if varA <= 1e-12 || varB <= 1e-12 {
		return 0, false
	}
	cov := sumAB - (sumA*sumB)/n
	r := cov / math.Sqrt(varA*varB)
	if math.IsNaN(r) || math.IsInf(r, 0) {
		return 0, false
	}
	if r > 1 {
		r = 1
	} else if r < -1 {
		r = -1
	}
	return r, true
}

// FindSharedIntroWindow cross-correlates two episode audio fingerprints to locate the best
// shared intro window (duration in [15s, 150s], normalized correlation >= 0.78).
func FindSharedIntroWindow(a, b []AudioFeatureFrame) (IntroWindow, bool) {
	if len(a) < minIntroDurationSec || len(b) < minIntroDurationSec {
		return IntroWindow{}, false
	}

	var best IntroWindow
	bestScore := 0.0
	found := false

	minLag := -(len(a) - minIntroDurationSec)
	maxLag := len(b) - minIntroDurationSec

	for lag := minLag; lag <= maxLag; lag++ {
		startI := 0
		if lag < 0 {
			startI = -lag
		}
		endI := len(a)
		if bLimit := len(b) - lag; bLimit < endI {
			endI = bLimit
		}
		n := endI - startI
		if n < minIntroDurationSec {
			continue
		}

		// Precompute prefix sums along this lag diagonal for O(1) window correlation.
		pAE := make([]float64, n+1)
		pBE := make([]float64, n+1)
		pAE2 := make([]float64, n+1)
		pBE2 := make([]float64, n+1)
		pABE := make([]float64, n+1)
		pAZ := make([]float64, n+1)
		pBZ := make([]float64, n+1)
		pAZ2 := make([]float64, n+1)
		pBZ2 := make([]float64, n+1)
		pABZ := make([]float64, n+1)

		for k := 0; k < n; k++ {
			fa := a[startI+k]
			fb := b[startI+lag+k]
			pAE[k+1] = pAE[k] + fa.Energy
			pBE[k+1] = pBE[k] + fb.Energy
			pAE2[k+1] = pAE2[k] + fa.Energy*fa.Energy
			pBE2[k+1] = pBE2[k] + fb.Energy*fb.Energy
			pABE[k+1] = pABE[k] + fa.Energy*fb.Energy

			pAZ[k+1] = pAZ[k] + fa.ZeroCrossingRate
			pBZ[k+1] = pBZ[k] + fb.ZeroCrossingRate
			pAZ2[k+1] = pAZ2[k] + fa.ZeroCrossingRate*fa.ZeroCrossingRate
			pBZ2[k+1] = pBZ2[k] + fb.ZeroCrossingRate*fb.ZeroCrossingRate
			pABZ[k+1] = pABZ[k] + fa.ZeroCrossingRate*fb.ZeroCrossingRate
		}

		rangeCorr := func(l, r int) float64 {
			w := float64(r - l)
			if w < float64(minIntroDurationSec) {
				return 0
			}
			sAE := pAE[r] - pAE[l]
			sBE := pBE[r] - pBE[l]
			if sAE/w < 0.005 || sBE/w < 0.005 {
				return 0
			}
			rE, okE := pearsonFromSums(w, sAE, sBE, pAE2[r]-pAE2[l], pBE2[r]-pBE2[l], pABE[r]-pABE[l])
			rZ, okZ := pearsonFromSums(w, pAZ[r]-pAZ[l], pBZ[r]-pBZ[l], pAZ2[r]-pAZ2[l], pBZ2[r]-pBZ2[l], pABZ[r]-pABZ[l])
			switch {
			case okE && okZ:
				return 0.7*rE + 0.3*rZ
			case okE:
				return rE
			case okZ:
				return rZ
			default:
				return 0
			}
		}

		// Mark seconds covered by any 15s sliding window meeting minIntroCorrelation.
		active := make([]bool, n)
		anyActive := false
		for k := 0; k <= n-minIntroDurationSec; k++ {
			if rangeCorr(k, k+minIntroDurationSec) >= minIntroCorrelation {
				anyActive = true
				for m := k; m < k+minIntroDurationSec; m++ {
					active[m] = true
				}
			}
		}
		if !anyActive {
			continue
		}

		// Extract contiguous active runs and validate full-span correlation.
		k := 0
		for k < n {
			if !active[k] {
				k++
				continue
			}
			s := k
			for k < n && active[k] {
				k++
			}
			e := k
			// Trim leading/trailing edge smear introduced by the 15s sliding window:
			// dropping non-matching boundary seconds (1..3s lookahead) strictly improves full-span correlation.
			for {
				cur := rangeCorr(s, e)
				bestStep := 0
				bestC := cur + 0.002
				for step := 1; step <= 3 && e-(s+step) >= minIntroDurationSec; step++ {
					if c := rangeCorr(s+step, e); c > bestC {
						bestC = c
						bestStep = step
					}
				}
				if bestStep == 0 {
					break
				}
				s += bestStep
			}
			for {
				cur := rangeCorr(s, e)
				bestStep := 0
				bestC := cur + 0.002
				for step := 1; step <= 3 && (e-step)-s >= minIntroDurationSec; step++ {
					if c := rangeCorr(s, e-step); c > bestC {
						bestC = c
						bestStep = step
					}
				}
				if bestStep == 0 {
					break
				}
				e -= bestStep
			}
			if e-s > maxIntroDurationSec {
				// Pick the highest-correlation maxIntroDurationSec sub-window.
				bestSubStart := s
				bestSubCorr := -1.0
				for sub := s; sub <= e-maxIntroDurationSec; sub++ {
					c := rangeCorr(sub, sub+maxIntroDurationSec)
					if c > bestSubCorr {
						bestSubCorr = c
						bestSubStart = sub
					}
				}
				s = bestSubStart
				e = s + maxIntroDurationSec
			}
			if e-s < minIntroDurationSec {
				continue
			}
			corr := rangeCorr(s, e)
			if corr < minIntroCorrelation {
				continue
			}
			score := float64(e-s) * corr
			if !found || score > bestScore {
				found = true
				bestScore = score
				best = IntroWindow{
					StartA:      startI + s,
					EndA:        startI + e,
					StartB:      startI + lag + s,
					EndB:        startI + lag + e,
					Correlation: corr,
				}
			}
		}
	}

	return best, found
}

var (
	reBlackDetect   = regexp.MustCompile(`black_start:([0-9]+(?:\.[0-9]+)?)\s+black_end:([0-9]+(?:\.[0-9]+)?)\s+black_duration:([0-9]+(?:\.[0-9]+)?)`)
	reSilenceDetect = regexp.MustCompile(`silence_end:\s*([0-9]+(?:\.[0-9]+)?)\s*\|\s*silence_duration:\s*([0-9]+(?:\.[0-9]+)?)`)
)

// ParseBlackAndSilenceDetect parses FFmpeg blackdetect and silencedetect stderr lines
// from the tail of a video and returns the absolute CreditsStart timestamp in seconds.
func ParseBlackAndSilenceDetect(stderr string, seekOffsetSec, durationSec float64) (float64, bool) {
	if strings.TrimSpace(stderr) == "" {
		return 0, false
	}
	if seekOffsetSec < 0 {
		seekOffsetSec = 0
	}
	minAllowed := 0.0
	if durationSec > float64(creditsTailWindowSec) {
		minAllowed = durationSec - float64(creditsTailWindowSec)
	}
	maxAllowed := math.Inf(1)
	if durationSec > creditsMinEOFMargin {
		maxAllowed = durationSec - creditsMinEOFMargin
	}

	var blackCandidates []float64
	for _, m := range reBlackDetect.FindAllStringSubmatch(stderr, -1) {
		startRel, err1 := strconv.ParseFloat(m[1], 64)
		dur, err2 := strconv.ParseFloat(m[3], 64)
		if err1 != nil || err2 != nil || dur < 0.5 {
			continue
		}
		absStart := seekOffsetSec + startRel
		if absStart >= minAllowed && absStart <= maxAllowed {
			blackCandidates = append(blackCandidates, absStart)
		}
	}
	if len(blackCandidates) > 0 {
		sort.Float64s(blackCandidates)
		return math.Round(blackCandidates[0]*1000) / 1000, true
	}

	var silenceCandidates []float64
	for _, m := range reSilenceDetect.FindAllStringSubmatch(stderr, -1) {
		endRel, err1 := strconv.ParseFloat(m[1], 64)
		dur, err2 := strconv.ParseFloat(m[2], 64)
		if err1 != nil || err2 != nil || dur < 1.0 {
			continue
		}
		startRel := endRel - dur
		if startRel < 0 {
			startRel = 0
		}
		absStart := seekOffsetSec + startRel
		if absStart >= minAllowed && absStart <= maxAllowed {
			silenceCandidates = append(silenceCandidates, absStart)
		}
	}
	if len(silenceCandidates) > 0 {
		sort.Float64s(silenceCandidates)
		return math.Round(silenceCandidates[0]*1000) / 1000, true
	}

	return 0, false
}

func (d *IntroDetector) extractAudioFingerprint(ctx context.Context, mediaPath string) ([]AudioFeatureFrame, error) {
	tCtx, cancel := context.WithTimeout(ctx, ffmpegIntroTimeout)
	defer cancel()

	cmd := exec.CommandContext(tCtx, d.ffmpegPath,
		"-nostdin",
		"-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "file,pipe",
		"-t", strconv.Itoa(introScanWindowSec),
		"-i", mediaPath,
		"-vn", "-sn", "-dn",
		"-ac", "1",
		"-ar", strconv.Itoa(introSampleRate),
		"-f", "s16le",
		"pipe:1",
	)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, remaining: maxPCMReadBytes}
	cmd.Stderr = &limitedWriter{w: &stderr, remaining: maxFFmpegStderrBytes}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg audio fingerprint failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return ComputeAudioFeatures(stdout.Bytes(), introSampleRate), nil
}

func (d *IntroDetector) detectCreditsStart(ctx context.Context, mediaPath string, durationSec float64) (float64, bool, error) {
	if durationSec <= 60 {
		return 0, false, nil
	}
	seekOffset := durationSec - float64(creditsTailWindowSec)
	if seekOffset < 0 {
		seekOffset = 0
	}

	tCtx, cancel := context.WithTimeout(ctx, ffmpegIntroTimeout)
	defer cancel()

	cmd := exec.CommandContext(tCtx, d.ffmpegPath,
		"-nostdin",
		"-hide_banner", "-nostats",
		"-protocol_whitelist", "file,pipe",
		"-ss", strconv.FormatFloat(seekOffset, 'f', 3, 64),
		"-i", mediaPath,
		"-vf", "blackdetect=d=0.5:pix_th=0.10",
		"-af", "silencedetect=n=-45dB:d=1.0",
		"-f", "null", "-",
	)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, remaining: maxFFmpegStderrBytes}
	if err := cmd.Run(); err != nil {
		return 0, false, fmt.Errorf("ffmpeg credits detection failed: %w", err)
	}
	ts, ok := ParseBlackAndSilenceDetect(stderr.String(), seekOffset, durationSec)
	return ts, ok, nil
}

type limitedWriter struct {
	w         io.Writer
	remaining int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.remaining <= 0 {
		return len(p), nil
	}
	toWrite := p
	if len(toWrite) > l.remaining {
		toWrite = toWrite[:l.remaining]
	}
	n, err := l.w.Write(toWrite)
	l.remaining -= n
	if err != nil {
		return n, err
	}
	return len(p), nil
}
