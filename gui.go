package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

// Segment represents a time range for muting audio
type Segment struct {
	Start float64 // Start time in seconds
	End   float64 // End time in seconds
}

// SubtitleStream represents an embedded subtitle stream
type SubtitleStream struct {
	Index    int
	Language string
	Title    string
	Codec    string
	Forced   bool // only covers foreign-language lines, not the full dialogue
}

// SwearKillerApp holds the GUI state
type SwearKillerApp struct {
	srtPath    string
	videoPath  string
	outputPath string
	offset     float64
	swears     []string

	srtLabel        *widget.Label
	srtButton       *widget.Button
	videoLabel      *widget.Label
	videoButton     *widget.Button
	folderButton    *widget.Button
	outputLabel     *widget.Label
	offsetEntry     *widget.Entry
	logText         *widget.Entry
	processBtn      *widget.Button
	executeBtn      *widget.Button
	progressBar     *widget.ProgressBarInfinite
	realProgressBar *widget.ProgressBar
	progressLabel   *widget.Label
	autoOutput      *widget.Check
	wordLevelMute   *widget.Check
	settingsBtn     *widget.Button
	lastCommand     string
	lastSegments    []Segment
	subdlAPIKey     string
	myWindow        fyne.Window
}

// parseSRTTime converts SRT timestamp (e.g., "00:01:23,456") to seconds
func parseSRTTime(srtTime string) (float64, error) {
	// Replace comma with period for parsing milliseconds
	srtTime = strings.Replace(srtTime, ",", ".", 1)
	// Parse as duration (HH:MM:SS.sss)
	d, err := time.Parse("15:04:05.000", srtTime)
	if err != nil {
		return 0, fmt.Errorf("failed to parse SRT time %s: %v", srtTime, err)
	}
	// Convert to seconds
	seconds := float64(d.Hour()*3600+d.Minute()*60+d.Second()) + float64(d.Nanosecond())/1e9
	return seconds, nil
}

// decodeSubtitleText converts raw SRT bytes to a UTF-8 string, honoring a
// UTF-8 or UTF-16 (LE/BE) byte-order mark. Many Blu-ray rips ship UTF-16 SRTs,
// which otherwise read as text interleaved with NUL bytes and match nothing.
func decodeSubtitleText(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}):
		return string(data[3:])
	case bytes.HasPrefix(data, []byte{0xFF, 0xFE}), bytes.HasPrefix(data, []byte{0xFE, 0xFF}):
		var order binary.ByteOrder = binary.LittleEndian
		if data[0] == 0xFE {
			order = binary.BigEndian
		}
		data = data[2:]
		units := make([]uint16, len(data)/2)
		for i := range units {
			units[i] = order.Uint16(data[i*2:])
		}
		return string(utf16.Decode(units))
	default:
		return string(data)
	}
}

// SwearCue is a subtitle line (with offset applied) that contains a swear.
type SwearCue struct {
	Segment
	Text string // lowercased subtitle text
}

// compileSwearPatterns builds whole-word, case-insensitive matchers for swears
// (avoids muting innocent words like "Christmas" for "christ" or "peacock" for "cock").
func compileSwearPatterns(swears []string) []*regexp.Regexp {
	patterns := make([]*regexp.Regexp, 0, len(swears))
	for _, swear := range swears {
		swear = strings.TrimSpace(swear)
		if swear == "" {
			continue
		}
		patterns = append(patterns, regexp.MustCompile(`\b`+regexp.QuoteMeta(strings.ToLower(swear))+`\b`))
	}
	return patterns
}

// findSwearSpans returns the distinct [start, end) character ranges in a
// lowercased text that match any swear, merging overlaps so "mother fucker"
// counts once even though "fucker" also matches inside it.
func findSwearSpans(text string, patterns []*regexp.Regexp) [][2]int {
	var spans [][2]int
	for _, pattern := range patterns {
		for _, m := range pattern.FindAllStringIndex(text, -1) {
			spans = append(spans, [2]int{m[0], m[1]})
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })

	var merged [][2]int
	for _, span := range spans {
		if n := len(merged); n > 0 && span[0] < merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], span[1])
			continue
		}
		merged = append(merged, span)
	}
	return merged
}

// subtitleCue is one subtitle line: when it's shown and its text.
type subtitleCue struct {
	Start, End float64
	Text       string
}

var srtTimePattern = regexp.MustCompile(`(\d{2}:\d{2}:\d{2},\d{3})\s*-->\s*(\d{2}:\d{2}:\d{2},\d{3})`)

// parseSRTFile reads every subtitle line in an SRT file.
func parseSRTFile(srtPath string) ([]subtitleCue, error) {
	data, err := os.ReadFile(srtPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open SRT file: %v", err)
	}

	var cues []subtitleCue
	var current *subtitleCue
	finishCue := func() {
		if current != nil {
			current.Text = strings.TrimSpace(current.Text)
			cues = append(cues, *current)
			current = nil
		}
	}
	scanner := bufio.NewScanner(strings.NewReader(decodeSubtitleText(data)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			finishCue()
			continue
		}
		if current == nil {
			if matches := srtTimePattern.FindStringSubmatch(line); matches != nil {
				start, err := parseSRTTime(matches[1])
				if err != nil {
					return nil, err
				}
				end, err := parseSRTTime(matches[2])
				if err != nil {
					return nil, err
				}
				current = &subtitleCue{Start: start, End: end}
			}
			continue
		}
		current.Text += line + " "
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading SRT file: %v", err)
	}
	finishCue()
	if len(cues) == 0 {
		return nil, fmt.Errorf("no subtitle timestamps found in %s; it may be empty or not an SRT file", filepath.Base(srtPath))
	}
	return cues, nil
}

// shiftCues returns the cues moved later by seconds (earlier if negative),
// dropping any that would start before the video does.
func shiftCues(cues []subtitleCue, seconds float64) []subtitleCue {
	if seconds == 0 {
		return cues
	}
	shifted := make([]subtitleCue, 0, len(cues))
	for _, cue := range cues {
		if cue.Start+seconds >= 0 {
			shifted = append(shifted, subtitleCue{Start: cue.Start + seconds, End: cue.End + seconds, Text: cue.Text})
		}
	}
	return shifted
}

// findSwearTimestamps searches an SRT file for swear words and returns the subtitle lines containing them
func (app *SwearKillerApp) findSwearTimestamps(srtPath string, swears []string, offset float64) ([]SwearCue, error) {
	cues, err := parseSRTFile(srtPath)
	if err != nil {
		return nil, err
	}
	return app.swearCues(cues, swears, offset), nil
}

// swearCues returns the subtitle lines containing swears, shifted by offset seconds.
func (app *SwearKillerApp) swearCues(cues []subtitleCue, swears []string, offset float64) []SwearCue {
	swearPatterns := compileSwearPatterns(swears)
	var found []SwearCue
	for _, cue := range cues {
		text := strings.ToLower(cue.Text)
		for _, pattern := range swearPatterns {
			if !pattern.MatchString(text) {
				continue
			}
			start, end := cue.Start+offset, cue.End+offset
			if start < 0 || end < 0 {
				app.log(fmt.Sprintf("Warning: Offset %f makes segment (%f, %f) negative, skipping", offset, cue.Start, cue.End))
			} else {
				found = append(found, SwearCue{Segment: Segment{Start: start, End: end}, Text: text})
			}
			break
		}
	}
	return found
}

// mergeSegments combines overlapping or close segments (within 1 second)
func mergeSegments(segments []Segment) []Segment {
	if len(segments) == 0 {
		return segments
	}
	// Sort segments by start time
	sort.Slice(segments, func(i, j int) bool {
		return segments[i].Start < segments[j].Start
	})

	var merged []Segment
	current := segments[0]
	for i := 1; i < len(segments); i++ {
		if segments[i].Start <= current.End+1.0 {
			// Merge if segments overlap or are within 1 second
			if segments[i].End > current.End {
				current.End = segments[i].End
			}
		} else {
			merged = append(merged, current)
			current = segments[i]
		}
	}
	merged = append(merged, current)
	return merged
}

// detectEmbeddedSubtitles uses ffprobe to find embedded subtitle streams with detailed info
func detectEmbeddedSubtitles(videoPath string) ([]SubtitleStream, error) {
	// Get subtitle stream info in JSON format
	cmd := exec.Command("ffprobe", "-v", "quiet", "-print_format", "json", "-show_streams", "-select_streams", "s", videoPath)
	output, err := cmd.Output()
	if err != nil {
		return nil, err
	}

	// Use proper JSON parsing instead of line-by-line parsing
	var jsonData struct {
		Streams []struct {
			Index       int    `json:"index"`
			CodecType   string `json:"codec_type"`
			CodecName   string `json:"codec_name"`
			Disposition struct {
				Forced int `json:"forced"`
			} `json:"disposition"`
			Tags struct {
				Language string `json:"language"`
				Title    string `json:"title"`
			} `json:"tags"`
		} `json:"streams"`
	}

	err = json.Unmarshal(output, &jsonData)
	if err != nil {
		return nil, fmt.Errorf("failed to parse JSON: %v", err)
	}

	var streams []SubtitleStream
	subtitleStreamCount := 0

	for _, stream := range jsonData.Streams {
		if stream.CodecType == "subtitle" {
			// Determine display title
			displayTitle := stream.Tags.Title
			if displayTitle == "" {
				displayTitle = formatLanguageDisplay(stream.Tags.Language)
				if displayTitle == "Unknown" || displayTitle == "" {
					displayTitle = fmt.Sprintf("Track %d", subtitleStreamCount+1)
				}
			}

			languageDisplay := formatLanguageDisplay(stream.Tags.Language)

			finalStream := SubtitleStream{
				Index:    subtitleStreamCount,
				Language: stream.Tags.Language,
				Title:    fmt.Sprintf("%s - [%s]", displayTitle, languageDisplay),
				Codec:    stream.CodecName,
				Forced:   stream.Disposition.Forced == 1 || strings.Contains(strings.ToLower(stream.Tags.Title), "forced"),
			}

			streams = append(streams, finalStream)
			subtitleStreamCount++
		}
	}

	return streams, nil
}

// formatSubtitleTitle creates VLC-style subtitle titles
func formatSubtitleTitle(stream *SubtitleStream, trackNum int) string {
	if stream.Title != "" && !isSubtitleCodec(stream.Title) {
		return stream.Title
	}

	// Generate a title like VLC does
	if stream.Language != "" {
		switch strings.ToLower(stream.Language) {
		case "eng", "en":
			if strings.Contains(strings.ToLower(stream.Title), "sdh") {
				return "SDH"
			}
			return "English"
		case "spa", "es":
			return "Spanish"
		case "fre", "fr", "fra":
			return "French"
		case "ger", "de", "deu":
			return "German"
		default:
			return fmt.Sprintf("Track %d", trackNum+1)
		}
	}

	return fmt.Sprintf("Track %d", trackNum+1)
}

// formatLanguageDisplay formats language codes like VLC
func formatLanguageDisplay(lang string) string {
	if lang == "" {
		return "Unknown"
	}

	switch strings.ToLower(lang) {
	case "eng", "en":
		return "English"
	case "spa", "es":
		return "Spanish"
	case "fre", "fr", "fra":
		return "French"
	case "ger", "de", "deu":
		return "German"
	case "ita", "it":
		return "Italian"
	case "por", "pt":
		return "Portuguese"
	case "jpn", "ja":
		return "Japanese"
	case "kor", "ko":
		return "Korean"
	case "chi", "zh", "zho":
		return "Chinese"
	case "rus", "ru":
		return "Russian"
	case "ara", "ar":
		return "Arabic"
	case "hin", "hi":
		return "Hindi"
	default:
		return strings.ToUpper(lang)
	}
}

// extractJSONValue extracts a value from a JSON line like "key": "value"
func extractJSONValue(line, key string) string {
	// Look for "key": "value" pattern
	pattern := fmt.Sprintf(`"%s":\s*"([^"]*)"`, key)
	re := regexp.MustCompile(pattern)
	matches := re.FindStringSubmatch(line)
	if len(matches) > 1 {
		return matches[1]
	}
	return ""
}

// isSubtitleCodec checks if a codec is a subtitle codec
func isSubtitleCodec(codec string) bool {
	if codec == "" {
		return false
	}

	// If it's just marked as "subtitle", accept it
	if strings.ToLower(codec) == "subtitle" {
		return true
	}

	subtitleCodecs := []string{
		"subrip", "srt", "ass", "ssa", "webvtt", "mov_text",
		"dvd_subtitle", "hdmv_pgs_subtitle", "dvb_subtitle",
		"text", "pgs", "vobsub", "subtitle",
	}

	for _, subCodec := range subtitleCodecs {
		if strings.Contains(strings.ToLower(codec), subCodec) {
			return true
		}
	}
	return false
}

// extractEmbeddedSubtitle extracts a specific subtitle stream to an SRT file
func extractEmbeddedSubtitle(videoPath string, streamIndex int, outputPath string) error {
	cmd := exec.Command("ffmpeg", "-i", videoPath, "-map", fmt.Sprintf("0:s:%d", streamIndex), "-c:s", "srt", "-y", outputPath)
	return cmd.Run()
}

const (
	whisperModelName = "base.en"
	whisperModelURL  = "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-base.en.bin"

	// clipPadding is how much audio around each subtitle line is given to
	// speech recognition, since subtitle timing is often loose.
	clipPadding = 0.5
	// Whisper's word times land slightly after the word actually starts, so
	// mute a little before and after to avoid clipping the edges.
	mutePaddingBefore = 0.3
	mutePaddingAfter  = 0.2
)

// whisperModelPath returns where the speech recognition model is stored
// (~/Library/Application Support/swear-killer/models on macOS).
func whisperModelPath() string {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(configDir, "swear-killer", "models", "ggml-"+whisperModelName+".bin")
}

// whisperSetupProblem returns what's missing for word-level muting, or "" if ready.
func whisperSetupProblem() string {
	if _, err := exec.LookPath("whisper-cli"); err != nil {
		return "whisper-cpp is not installed"
	}
	if _, err := os.Stat(whisperModelPath()); err != nil {
		return "the speech model is not downloaded"
	}
	return ""
}

// wholeLineSegments mutes each subtitle line for its full duration.
func wholeLineSegments(cues []SwearCue) []Segment {
	segments := make([]Segment, len(cues))
	for i, cue := range cues {
		segments[i] = cue.Segment
	}
	return segments
}

// spokenWord is a word heard by speech recognition, with times in seconds
// relative to the start of the audio clip.
type spokenWord struct {
	Text       string
	Start, End float64
}

// parseWhisperWords reads whisper-cli's full JSON output and groups its
// tokens into words, using DTW token timestamps (much more accurate than
// whisper's default segment timing).
func parseWhisperWords(jsonPath string) ([]spokenWord, error) {
	data, err := os.ReadFile(jsonPath)
	if err != nil {
		return nil, err
	}
	var output struct {
		Transcription []struct {
			Tokens []struct {
				Text    string `json:"text"`
				TDTW    int64  `json:"t_dtw"` // centiseconds, -1 if unavailable
				Offsets struct {
					From int64 `json:"from"` // milliseconds
					To   int64 `json:"to"`
				} `json:"offsets"`
			} `json:"tokens"`
		} `json:"transcription"`
	}
	if err := json.Unmarshal(data, &output); err != nil {
		return nil, err
	}

	var words []spokenWord
	for _, segment := range output.Transcription {
		for _, token := range segment.Tokens {
			if strings.HasPrefix(token.Text, "[_") { // special tokens like [_BEG_]
				continue
			}
			start := float64(token.Offsets.From) / 1000
			if token.TDTW >= 0 {
				start = float64(token.TDTW) / 100
			}
			end := float64(token.Offsets.To) / 1000
			// A leading space marks the start of a new word; other tokens
			// continue the current one ("Fuck" + "in" + "'").
			if strings.HasPrefix(token.Text, " ") || len(words) == 0 {
				if len(words) > 0 {
					words[len(words)-1].End = start
				}
				words = append(words, spokenWord{Text: strings.TrimSpace(token.Text), Start: start, End: max(end, start)})
				continue
			}
			words[len(words)-1].Text += token.Text
			words[len(words)-1].End = max(end, words[len(words)-1].End)
		}
	}
	// The last word has no following word to mark its end, and its
	// non-DTW end time can be early, so assume it lasts at least half a second.
	if n := len(words); n > 0 {
		words[n-1].End = max(words[n-1].End, words[n-1].Start+0.5)
	}
	return words, nil
}

// selfCensoredPattern matches profanity whisper wrote with asterisks ("f*ck").
var selfCensoredPattern = regexp.MustCompile(`[a-z]\*+[a-z]`)

// pinpointSwears returns mute segments, in video time, for each swear heard
// in a clip that starts at clipStart.
func pinpointSwears(words []spokenWord, clipStart float64, patterns []*regexp.Regexp) []Segment {
	var transcript strings.Builder
	wordStarts := make([]int, len(words)) // character offset of each word in transcript
	for i, word := range words {
		if i > 0 {
			transcript.WriteByte(' ')
		}
		wordStarts[i] = transcript.Len()
		transcript.WriteString(strings.ToLower(word.Text))
	}
	wordAt := func(charPos int) int {
		return sort.Search(len(wordStarts), func(i int) bool { return wordStarts[i] > charPos }) - 1
	}
	muteWords := func(first, last int) Segment {
		return Segment{
			Start: max(0, clipStart+words[first].Start-mutePaddingBefore),
			End:   clipStart + words[last].End + mutePaddingAfter,
		}
	}

	var segments []Segment
	for _, span := range findSwearSpans(transcript.String(), patterns) {
		segments = append(segments, muteWords(wordAt(span[0]), wordAt(span[1]-1)))
	}
	for i, word := range words {
		if selfCensoredPattern.MatchString(strings.ToLower(word.Text)) {
			segments = append(segments, muteWords(i, i))
		}
	}
	return segments
}

// audioChannelCount returns the channel count of the first audio stream, or 0 if unknown.
func audioChannelCount(videoPath string) int {
	output, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=channels", "-of", "csv=p=0", videoPath).Output()
	if err != nil {
		return 0
	}
	count, _ := strconv.Atoi(strings.TrimSpace(string(output)))
	return count
}

// transcribeWindows runs speech recognition on each time window of the
// video's audio. It returns the words heard in each window (times relative to
// the window's start), or nil for a window that couldn't be transcribed.
func transcribeWindows(videoPath string, windows []Segment) ([][]spokenWord, error) {
	clipDir, err := os.MkdirTemp("", "swear-killer-clips-")
	if err != nil {
		return nil, fmt.Errorf("creating temp folder: %v", err)
	}
	defer os.RemoveAll(clipDir)

	downmix := []string{"-ac", "1"}
	if audioChannelCount(videoPath) >= 6 {
		// 5.1/7.1 mixes keep dialogue in the center channel; isolating it
		// removes music and effects and makes recognition far more accurate.
		downmix = []string{"-af", "pan=mono|c0=FC"}
	}

	whisperArgs := []string{"-m", whisperModelPath(), "-dtw", whisperModelName, "-nfa", "-ojf", "-np", "-l", "en"}
	for i, window := range windows {
		clipPath := filepath.Join(clipDir, fmt.Sprintf("clip%04d.wav", i))
		ffmpegArgs := []string{"-v", "error", "-y",
			"-ss", fmt.Sprintf("%.3f", window.Start),
			"-t", fmt.Sprintf("%.3f", window.End-window.Start),
			"-i", videoPath, "-map", "0:a:0"}
		ffmpegArgs = append(ffmpegArgs, downmix...)
		ffmpegArgs = append(ffmpegArgs, "-ar", "16000", clipPath)
		if output, err := exec.Command("ffmpeg", ffmpegArgs...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("extracting audio at %.1fs: %v: %s", window.Start, err, strings.TrimSpace(string(output)))
		}
		whisperArgs = append(whisperArgs, "-f", clipPath)
	}

	// One whisper-cli run for all clips so the model only loads once. It exits
	// with an error if any clip is unreadable (e.g. a subtitle timed past the
	// end of the audio), but still transcribes the rest. Only fail if it
	// produced nothing at all.
	output, whisperErr := exec.Command("whisper-cli", whisperArgs...).CombinedOutput()
	if whisperErr != nil {
		if results, _ := filepath.Glob(filepath.Join(clipDir, "*.json")); len(results) == 0 {
			details := strings.TrimSpace(string(output))
			if len(details) > 500 {
				details = details[len(details)-500:]
			}
			return nil, fmt.Errorf("whisper-cli: %v: %s", whisperErr, details)
		}
	}

	heard := make([][]spokenWord, len(windows))
	for i := range windows {
		heard[i], _ = parseWhisperWords(filepath.Join(clipDir, fmt.Sprintf("clip%04d.wav.json", i)))
	}
	return heard, nil
}

// pinpointSwearSegments runs speech recognition on the audio of each subtitle
// line to mute just the swear words. Lines where it can't hear every swear the
// subtitle contains fall back to muting the whole line, so nothing slips through.
func pinpointSwearSegments(videoPath string, cues []SwearCue, patterns []*regexp.Regexp) (segments []Segment, pinpointed int, err error) {
	windows := make([]Segment, len(cues))
	for i, cue := range cues {
		windows[i] = Segment{Start: max(0, cue.Start-clipPadding), End: cue.End + clipPadding}
	}
	heard, err := transcribeWindows(videoPath, windows)
	if err != nil {
		return nil, 0, err
	}
	for i, cue := range cues {
		found := pinpointSwears(heard[i], windows[i].Start, patterns)
		if heard[i] == nil || len(found) < len(findSwearSpans(cue.Text, patterns)) {
			segments = append(segments, cue.Segment)
			continue
		}
		segments = append(segments, found...)
		pinpointed++
	}
	return segments, pinpointed, nil
}

const (
	// syncSamples is how many subtitle lines, spread across the video, are
	// listened to when checking that subtitles match the audio.
	syncSamples = 12
	// syncSearchPadding is how far either side of each sampled line to listen,
	// which is also the largest timing difference the check can find and fix.
	syncSearchPadding = 6.0
	// syncTolerance is how closely a sampled line must agree with the others
	// to count as a match, in seconds.
	syncTolerance = 0.5
	// syncIgnoreBelow is the timing difference too small to be worth fixing.
	syncIgnoreBelow = 0.3
)

var (
	subtitleMarkupPattern = regexp.MustCompile(`<[^>]*>|\{[^}]*\}|\[[^\]]*\]|\([^)]*\)|^[A-Z][A-Z .']+:`)
	syncWordPattern       = regexp.MustCompile(`[a-z0-9']+`)
	// syncCommonWords are too common to show where a line is in the audio.
	syncCommonWords = map[string]bool{"that": true, "this": true, "with": true, "have": true, "what": true, "your": true,
		"there": true, "they": true, "just": true, "know": true, "from": true, "will": true, "were": true, "here": true,
		"been": true, "them": true, "then": true, "well": true, "about": true, "like": true, "come": true, "right": true,
		"yeah": true, "okay": true, "it's": true, "don't": true, "i'm": true, "that's": true, "you're": true, "gonna": true}
)

// syncWords returns the distinctive words of a subtitle or transcript, with
// each word's position as a fraction of the way through the text.
func syncWords(text string) (words []string, positions []float64) {
	text = strings.ToLower(subtitleMarkupPattern.ReplaceAllString(text, " "))
	for _, match := range syncWordPattern.FindAllStringIndex(text, -1) {
		word := strings.Trim(text[match[0]:match[1]], "'")
		if len(word) < 4 || syncCommonWords[word] {
			continue
		}
		words = append(words, word)
		positions = append(positions, float64(match[0])/float64(max(1, len(text))))
	}
	return words, positions
}

func median(values []float64) float64 {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	middle := len(sorted) / 2
	if len(sorted)%2 == 0 {
		return (sorted[middle-1] + sorted[middle]) / 2
	}
	return sorted[middle]
}

// measureSubtitleOffset listens to a sample of subtitle lines spread across
// the video and works out how many seconds late the speech is compared with
// the subtitles (negative means the subtitles are late). matched counts the
// sampled lines heard at that timing, out of the heard lines clear
// enough to time. isMatch is false when too few agree, meaning the
// subtitles are for a different cut or frame rate, or a different video.
func measureSubtitleOffset(videoPath string, cues []subtitleCue) (offset float64, matched, heard int, isMatch bool, err error) {
	var candidates []subtitleCue
	for _, cue := range cues {
		if words, _ := syncWords(cue.Text); len(words) >= 2 && cue.End-cue.Start >= 0.8 && cue.End-cue.Start <= 8 &&
			!strings.Contains(cue.Text, "♪") {
			candidates = append(candidates, cue)
		}
	}
	if len(candidates) < 4 {
		return 0, 0, 0, false, fmt.Errorf("the subtitles have too few lines of dialogue to check against the audio")
	}

	// Two rounds of evenly spaced samples, skipping the very start and end
	// (credits, recaps); the second samples halfway between the first's.
	// Fewer lines give a timing estimate that can be off by over half a second.
	n := min(syncSamples, len(candidates))
	samples := make([]subtitleCue, 0, 2*n)
	for round := range 2 {
		for i := range n {
			samples = append(samples, candidates[((4*i+1+2*round)*len(candidates))/(4*n)])
		}
	}
	lineOffsets, err := timeSubtitleLines(videoPath, samples)
	if err != nil {
		return 0, 0, 0, false, err
	}

	// Lines the audio can't confirm (music, shouting, mumbling) are no
	// evidence either way, so only lines heard clearly enough to time count.
	heard = len(lineOffsets)
	if heard == 0 {
		return 0, 0, 0, false, nil
	}
	offset = median(lineOffsets)
	var inliers []float64
	for _, o := range lineOffsets {
		if math.Abs(o-offset) <= syncTolerance {
			inliers = append(inliers, o)
		}
	}
	matched = len(inliers)
	offset = median(inliers)
	// Calibrated on Breaking Bad and Die Hard 2: matching subtitles agree on
	// 11-24 lines (48-100% of those heard); wrong-speed, wrong-episode and
	// wrong-movie subtitles on at most 2.
	isMatch = matched >= 6 && matched*5 >= heard*2
	if isMatch && math.Abs(offset) < syncIgnoreBelow {
		offset = 0
	}
	return offset, matched, heard, isMatch, nil
}

// timeSubtitleLines listens to the audio around each subtitle line and
// returns how late the speech was for each line it could clearly hear.
func timeSubtitleLines(videoPath string, samples []subtitleCue) ([]float64, error) {
	windows := make([]Segment, len(samples))
	for i, cue := range samples {
		windows[i] = Segment{Start: max(0, cue.Start-syncSearchPadding), End: cue.End + syncSearchPadding}
	}
	heard, err := transcribeWindows(videoPath, windows)
	if err != nil {
		return nil, err
	}
	// Compare when each subtitle word should be said with when it was heard;
	// a line counts once at least two of its words agree on the timing.
	var lineOffsets []float64
	for i, cue := range samples {
		words, positions := syncWords(cue.Text)
		var wordOffsets []float64
		for w, word := range words {
			expected := cue.Start + positions[w]*(cue.End-cue.Start)
			for _, spoken := range heard[i] {
				if spokenWords, _ := syncWords(spoken.Text); len(spokenWords) == 1 && spokenWords[0] == word {
					wordOffsets = append(wordOffsets, windows[i].Start+spoken.Start-expected)
				}
			}
		}
		if len(wordOffsets) < 2 {
			continue
		}
		lineOffset := median(wordOffsets)
		agreeing := 0
		for _, o := range wordOffsets {
			if math.Abs(o-lineOffset) <= 1 {
				agreeing++
			}
		}
		if agreeing >= 2 {
			lineOffsets = append(lineOffsets, lineOffset)
		}
	}
	return lineOffsets, nil
}

// SubDL (subdl.com) subtitle API. Variables so tests can point them at a fake server.
var (
	subdlSearchURL   = "https://api.subdl.com/api/v1/subtitles"
	subdlDownloadURL = "https://dl.subdl.com"
)

const (
	subdlKeyPage = "https://subdl.com/panel/api"
	// subdlMaxAttempts is how many different subtitles to download for one
	// episode before giving up when none match the audio.
	subdlMaxAttempts = 3
)

// flexInt decodes a JSON number that SubDL sometimes sends as a string or null.
type flexInt int

func (n *flexInt) UnmarshalJSON(data []byte) error {
	text := strings.Trim(string(data), `"`)
	if text == "null" || text == "" {
		*n = 0
		return nil
	}
	value, err := strconv.Atoi(text)
	if err != nil {
		return nil // unknown format: treat as missing rather than failing the search
	}
	*n = flexInt(value)
	return nil
}

type subdlPackFile struct {
	Name    string  `json:"name"`
	Season  flexInt `json:"season"`
	Episode flexInt `json:"episode"`
}

type subdlSubtitle struct {
	ReleaseName string          `json:"release_name"`
	Releases    []string        `json:"releases"`
	URL         string          `json:"url"`
	Season      flexInt         `json:"season"`
	Episode     flexInt         `json:"episode"`
	EpisodeFrom flexInt         `json:"episode_from"`
	EpisodeEnd  flexInt         `json:"episode_end"`
	FullSeason  bool            `json:"full_season"`
	Language    string          `json:"language"`
	UnpackFiles []subdlPackFile `json:"unpack_files"`
}

// isPack reports whether the subtitle is a season pack holding many episodes.
func (s subdlSubtitle) isPack() bool {
	return s.FullSeason || (s.EpisodeFrom > 0 && s.EpisodeEnd > s.EpisodeFrom)
}

// coversEpisode reports whether the subtitle includes the given episode.
func (s subdlSubtitle) coversEpisode(season, episode int) bool {
	if s.Season > 0 && int(s.Season) != season {
		return false
	}
	if !s.isPack() {
		return s.Episode == 0 || int(s.Episode) == episode
	}
	if len(s.UnpackFiles) > 0 {
		for _, file := range s.UnpackFiles {
			if int(file.Episode) == episode || episodeCode(file.Name) == fmt.Sprintf("S%02dE%02d", season, episode) {
				return true
			}
		}
		return false
	}
	return s.EpisodeFrom == 0 || (int(s.EpisodeFrom) <= episode && episode <= int(s.EpisodeEnd))
}

// subdlError is a SubDL failure with a message that says what to do about it.
type subdlError struct{ message string }

func (e subdlError) Error() string { return e.message }

// subdlRequest GETs a SubDL URL and returns the body, turning SubDL's error
// answers into helpful messages.
func subdlRequest(requestURL string) ([]byte, http.Header, error) {
	request, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("User-Agent", "SwearKiller/1.0")
	client := &http.Client{
		Timeout: 60 * time.Second,
		// Only follow redirects that stay on SubDL, so the API key never goes elsewhere.
		CheckRedirect: func(next *http.Request, _ []*http.Request) error {
			if next.URL.Hostname() != "subdl.com" && !strings.HasSuffix(next.URL.Hostname(), ".subdl.com") {
				return fmt.Errorf("SubDL redirected to an unexpected site")
			}
			return nil
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, nil, subdlError{fmt.Sprintf("couldn't reach SubDL (%v). Check your internet connection.", errors.Unwrap(err))}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return nil, nil, subdlError{fmt.Sprintf("download from SubDL was interrupted: %v", err)}
	}
	if response.StatusCode == http.StatusOK {
		return body, response.Header, nil
	}

	var answer struct {
		Error json.RawMessage `json:"error"`
	}
	json.Unmarshal(body, &answer)
	code := strings.Trim(string(answer.Error), `"`)
	switch {
	case strings.Contains(code, "download_limit"):
		return nil, nil, subdlError{"SubDL's daily download limit for your API key is used up. It resets at midnight UTC; run the folder again then and it will pick up where it stopped."}
	case code == "daily_limit":
		return nil, nil, subdlError{"SubDL's daily search limit for your API key is used up. It resets at midnight UTC."}
	case response.StatusCode == http.StatusForbidden || code == "not_authorized":
		return nil, nil, subdlError{"SubDL didn't accept the API key. Check it in Settings (get one free at " + subdlKeyPage + ")."}
	case response.StatusCode == http.StatusTooManyRequests:
		return nil, nil, subdlError{"SubDL is rate-limiting requests right now. Try again in a few minutes."}
	default:
		return nil, nil, subdlError{fmt.Sprintf("SubDL returned an error (HTTP %d %s)", response.StatusCode, code)}
	}
}

// subdlSearchEpisode finds English subtitles for one episode, including
// season packs that contain it.
func subdlSearchEpisode(apiKey, show string, season, episode int) (matchedTitle string, matchedYear int, found []subdlSubtitle, err error) {
	query := url.Values{
		"api_key":        {apiKey},
		"film_name":      {show},
		"type":           {"tv"},
		"season_number":  {strconv.Itoa(season)},
		"episode_number": {strconv.Itoa(episode)},
		"languages":      {"EN"},
		"subs_per_page":  {"30"},
		"releases":       {"1"}, // other release names each subtitle is known to fit
		"unpack":         {"1"}, // list the files inside season packs
	}
	body, _, err := subdlRequest(subdlSearchURL + "?" + query.Encode())
	if err != nil {
		return "", 0, nil, err
	}
	var answer struct {
		Status  bool            `json:"status"`
		Error   json.RawMessage `json:"error"`
		Results []struct {
			Name string  `json:"name"`
			Year flexInt `json:"year"`
		} `json:"results"`
		Subtitles []subdlSubtitle `json:"subtitles"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return "", 0, nil, subdlError{"SubDL sent a response this app doesn't understand"}
	}
	if !answer.Status || len(answer.Results) == 0 {
		return "", 0, nil, nil // SubDL doesn't know the show
	}
	for _, subtitle := range answer.Subtitles {
		if strings.EqualFold(subtitle.Language, "EN") && subtitle.coversEpisode(season, episode) {
			found = append(found, subtitle)
		}
	}
	return answer.Results[0].Name, int(answer.Results[0].Year), found, nil
}

// subdlDownload downloads a subtitle (a zip for packs and most single
// subtitles) and returns the SRT files in it by file name.
func subdlDownload(apiKey, downloadPath string) (map[string][]byte, error) {
	parsed, err := url.Parse(downloadPath)
	if err != nil || !strings.HasPrefix(parsed.Path, "/subtitle/") {
		return nil, subdlError{"SubDL listed a download this app doesn't recognize"}
	}
	body, _, err := subdlRequest(subdlDownloadURL + parsed.Path + "?" + url.Values{"api_key": {apiKey}}.Encode())
	if err != nil {
		// The search just succeeded with this key, so a refusal here is about
		// the plan's download allowance, not a bad key.
		if strings.HasPrefix(err.Error(), "SubDL didn't accept the API key") {
			return nil, subdlError{"SubDL refused the subtitle download. Your SubDL plan may not include API downloads, " +
				"or today's allowance is used up; check your usage at " + subdlKeyPage}
		}
		return nil, err
	}
	files := map[string][]byte{}
	if !bytes.HasPrefix(body, []byte("PK")) {
		files[filepath.Base(parsed.Path)] = body // a single subtitle file, not a zip
		return files, nil
	}
	archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, subdlError{fmt.Sprintf("the subtitle download from SubDL is a damaged zip file (%v)", err)}
	}
	for _, file := range archive.File {
		name := filepath.Base(file.Name)
		if file.FileInfo().IsDir() || strings.HasPrefix(file.Name, "__MACOSX") || strings.HasPrefix(name, ".") ||
			!strings.EqualFold(filepath.Ext(name), ".srt") || file.UncompressedSize64 > 8<<20 {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			continue
		}
		data, err := io.ReadAll(reader)
		reader.Close()
		if err == nil {
			files[name] = data
		}
	}
	if len(files) == 0 {
		return nil, subdlError{"the download from SubDL has no .srt subtitle files in it"}
	}
	return files, nil
}

// releaseInfo is what a release name says about how a video was made. Subtitles
// made for the same source (Blu-ray vs streaming vs TV) usually share timing.
type releaseInfo struct {
	source, group, resolution string
}

var (
	releaseGroupPattern = regexp.MustCompile(`(?i)(?:-([a-z0-9]{2,20})(?:\.[a-z0-9]{2,4})?$|\b(?:x26[45]|hevc|h\.?26[45])[ ._]+([a-z0-9]{2,20})\)?$)`)
	releaseSources      = []struct{ pattern, source string }{
		{`blu-?ray|bdrip|brrip|bdremux|remux`, "bluray"},
		{`web-?dl|web-?rip|\bweb\b|amzn|nf\b|dsnp|hmax|atvp`, "web"},
		{`hdtv|pdtv|sdtv`, "tv"},
		{`dvd`, "dvd"},
	}
	releaseParenGroupPattern = regexp.MustCompile(`\([^()]*\s([A-Za-z][A-Za-z0-9]{1,19})\)$`)
	releaseResolutions       = regexp.MustCompile(`(?i)(2160p|1080p|720p|576p|480p)`)
)

func parseRelease(name string) releaseInfo {
	lower := strings.ToLower(name)
	var info releaseInfo
	for _, s := range releaseSources {
		if regexp.MustCompile(s.pattern).MatchString(lower) {
			info.source = s.source
			break
		}
	}
	// Ignore trailing notes like "[23.976 FPS]".
	trimmed := strings.TrimSpace(regexp.MustCompile(`\s*\[[^\]]*\]\s*$`).ReplaceAllString(name, ""))
	if m := releaseGroupPattern.FindStringSubmatch(trimmed); m != nil {
		info.group = strings.ToLower(m[1] + m[2])
	} else if m := releaseParenGroupPattern.FindStringSubmatch(trimmed); m != nil && info.source != "" {
		// "Show (1080p BluRay x265 HEVC 10bit AAC 5.1 Silence)": the group is the last word.
		info.group = strings.ToLower(m[1])
	}
	if m := releaseResolutions.FindString(lower); m != "" {
		info.resolution = m
	}
	return info
}

// releaseScore rates how likely a subtitle made for one of names is timed
// like the video: same source matters most, then the same release group.
func releaseScore(video releaseInfo, names []string) int {
	best := 0
	for _, name := range names {
		subtitle := parseRelease(name)
		score := 0
		if video.source != "" && subtitle.source != "" {
			if video.source == subtitle.source {
				score += 40
			} else {
				score -= 40
			}
		}
		if video.group != "" && video.group == subtitle.group {
			score += 30
		}
		if video.resolution != "" && video.resolution == subtitle.resolution {
			score += 5
		}
		best = max(best, score)
	}
	return best
}

// showFromFileName guesses a show's name and year from an episode's file
// name ("Breaking Bad (2008) - S01E03 - ...", "Breaking.Bad.S01E03.1080p"),
// falling back to its folders ("Breaking Bad/Season 1/S01E03.mkv").
func showFromFileName(videoPath string) (name string, year int) {
	clean := func(text string) (string, int) {
		found := 0
		if m := regexp.MustCompile(`\b(19[3-9]\d|20\d\d)\b`).FindString(text); m != "" {
			found, _ = strconv.Atoi(m)
		}
		text = regexp.MustCompile(`[\[({][^\])}]*[\])}]`).ReplaceAllString(text, " ")
		text = regexp.MustCompile(`(?i)\b(19[3-9]\d|20\d\d)\b|\bseasons?\b.*$|\bs\d{1,2}(-s?\d{1,2})?\b.*$|\bcomplete\b.*$`).ReplaceAllString(text, " ")
		text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return r == '.' || r == '_' || r == ' ' }), " ")
		return strings.Trim(text, " -"), found
	}
	base := strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))
	if location := episodeCodePattern.FindStringIndex(base); location != nil {
		if name, year = clean(base[:location[0]]); name != "" {
			return name, year
		}
	}
	folder := filepath.Dir(videoPath)
	if regexp.MustCompile(`(?i)^(season|series|s)\s*\d+$`).MatchString(filepath.Base(folder)) {
		folder = filepath.Dir(folder)
	}
	return clean(filepath.Base(folder))
}

// sameShowName reports whether SubDL's title is the show we searched for.
func sameShowName(a, b string) bool {
	simplify := func(text string) string {
		text = strings.ToLower(strings.TrimPrefix(strings.ToLower(text), "the "))
		return regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(text, "")
	}
	return simplify(a) == simplify(b)
}

// subtitleFetcher downloads missing subtitles from SubDL during a folder run,
// preferring season packs so one download covers every episode in a season.
// It saves them next to each video as "<video name>.srt", which Jellyfin and
// later runs both pick up.
type subtitleFetcher struct {
	apiKey    string
	downloads int
	// written maps each .srt this run saved to the season it belongs to, so a
	// pack that doesn't match the audio can be replaced by the next one.
	written map[string]string
	seasons map[string]*seasonSubtitles
	tries   map[string]int // downloads attempted per video
}

// seasonSubtitles tracks the subtitle candidates tried for one season folder.
type seasonSubtitles struct {
	packs      []subdlSubtitle
	nextPack   int
	singles    map[int][]subdlSubtitle // per episode, best first
	nextSingle map[int]int
}

func newSubtitleFetcher(apiKey string) *subtitleFetcher {
	return &subtitleFetcher{apiKey: apiKey, written: map[string]string{}, seasons: map[string]*seasonSubtitles{}, tries: map[string]int{}}
}

// wrote reports whether this run saved the subtitle file at path.
func (f *subtitleFetcher) wrote(path string) bool {
	_, ok := f.written[path]
	return ok
}

// sidecarPath is where a downloaded subtitle for a video is saved.
func sidecarPath(videoPath string) string {
	return strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + ".srt"
}

// fetch downloads subtitles for videoPath and returns the saved .srt path.
// Each call for the same video tries the next-best candidate, so call it
// again when the previous one didn't match the audio.
func (f *subtitleFetcher) fetch(videoPath string, logf func(string)) (string, error) {
	code := episodeCode(filepath.Base(videoPath))
	if code == "" {
		return "", fmt.Errorf("can't search SubDL: the file name has no episode number like S01E03")
	}
	var season, episode int
	fmt.Sscanf(code, "S%02dE%02d", &season, &episode)
	key := fmt.Sprintf("%s|%d", filepath.Dir(videoPath), season)
	state := f.seasons[key]
	if state == nil {
		state = &seasonSubtitles{singles: map[int][]subdlSubtitle{}, nextSingle: map[int]int{}}
		f.seasons[key] = state
	}
	if _, searched := state.singles[episode]; !searched {
		packs, singles, err := f.search(videoPath, season, episode, logf)
		if err != nil {
			return "", err
		}
		state.singles[episode] = singles
		if state.packs == nil {
			state.packs = packs // the season's packs, reused for its other episodes
		}
	}
	if f.tries[videoPath] >= subdlMaxAttempts {
		return "", fmt.Errorf("tried %d different subtitles from SubDL for %s and none matched the audio. "+
			"Download an .srt yourself and put it next to the video", f.tries[videoPath], code)
	}

	sidecar := sidecarPath(videoPath)
	for state.nextPack < len(state.packs) {
		pack := state.packs[state.nextPack]
		state.nextPack++
		if !pack.coversEpisode(season, episode) {
			continue
		}
		f.tries[videoPath]++
		logf(fmt.Sprintf("Downloading season %d pack from SubDL: %s", season, pack.ReleaseName))
		files, err := subdlDownload(f.apiKey, pack.URL)
		if err != nil {
			return "", err
		}
		f.downloads++
		knownEpisodes := map[string]int{}
		for _, file := range pack.UnpackFiles {
			knownEpisodes[filepath.Base(file.Name)] = int(file.Episode)
		}
		saved := f.saveSeasonPack(filepath.Dir(videoPath), season, files, knownEpisodes, key)
		logf(fmt.Sprintf("Saved subtitles for %d episodes from the pack", saved))
		if f.wrote(sidecar) {
			return sidecar, nil
		}
	}

	singles := state.singles[episode]
	if state.nextSingle[episode] >= len(singles) {
		if f.tries[videoPath] == 0 {
			return "", fmt.Errorf("SubDL has no English subtitles for %s. Download an .srt yourself and put it next to the video", code)
		}
		return "", fmt.Errorf("none of SubDL's subtitles for %s matched the audio. Download an .srt yourself and put it next to the video", code)
	}
	single := singles[state.nextSingle[episode]]
	state.nextSingle[episode]++
	f.tries[videoPath]++
	logf(fmt.Sprintf("Downloading %s subtitles from SubDL: %s", code, single.ReleaseName))
	files, err := subdlDownload(f.apiKey, single.URL)
	if err != nil {
		return "", err
	}
	f.downloads++
	data := bestSubtitleFile(files, season, episode, nil)
	if data == nil {
		return "", fmt.Errorf("the SubDL download for %s didn't contain its subtitles", code)
	}
	if err := os.WriteFile(sidecar, data, 0644); err != nil {
		return "", fmt.Errorf("saving subtitles: %v", err)
	}
	f.written[sidecar] = key
	return sidecar, nil
}

// search looks the episode up on SubDL and returns its season packs and
// single-episode subtitles, each ordered by how likely they match the video.
func (f *subtitleFetcher) search(videoPath string, season, episode int, logf func(string)) (packs, singles []subdlSubtitle, err error) {
	show, year := showFromFileName(videoPath)
	if show == "" {
		return nil, nil, fmt.Errorf("couldn't tell the show's name from the file name or folders")
	}
	title, titleYear, found, err := subdlSearchEpisode(f.apiKey, show, season, episode)
	if err != nil {
		return nil, nil, err
	}
	if title == "" {
		return nil, nil, fmt.Errorf("SubDL doesn't know a show called %q. Rename the folder or files to the show's exact title", show)
	}
	if !sameShowName(title, show) || (year != 0 && titleYear != 0 && (titleYear < year-1 || titleYear > year+1)) {
		return nil, nil, fmt.Errorf("SubDL matched a different show: %q (%d) instead of %q (%d)", title, titleYear, show, year)
	}

	video := parseRelease(strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath)))
	score := func(s subdlSubtitle) int {
		return releaseScore(video, append([]string{s.ReleaseName}, s.Releases...))
	}
	for _, subtitle := range found {
		if subtitle.isPack() {
			packs = append(packs, subtitle)
		} else {
			singles = append(singles, subtitle)
		}
	}
	sort.SliceStable(packs, func(i, j int) bool { return score(packs[i]) > score(packs[j]) })
	sort.SliceStable(singles, func(i, j int) bool { return score(singles[i]) > score(singles[j]) })
	logf(fmt.Sprintf("SubDL: found %q with %d season packs and %d single-episode subtitles for S%02dE%02d", title, len(packs), len(singles), season, episode))
	return packs, singles, nil
}

// saveSeasonPack saves the pack's subtitle for every video in folder from
// that season that has no subtitles of its own yet, or whose subtitles came
// from an earlier pack this run. It returns how many it saved.
func (f *subtitleFetcher) saveSeasonPack(folder string, season int, files map[string][]byte, knownEpisodes map[string]int, key string) int {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return 0
	}
	saved := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || strings.HasPrefix(name, ".") || isCleanOutput(name) || !videoExtensions[strings.ToLower(filepath.Ext(name))] {
			continue
		}
		var videoSeason, episode int
		if _, err := fmt.Sscanf(episodeCode(name), "S%02dE%02d", &videoSeason, &episode); err != nil || videoSeason != season {
			continue
		}
		video := filepath.Join(folder, name)
		sidecar := sidecarPath(video)
		if fileExists(sidecar) && !f.wrote(sidecar) {
			continue // the user's own subtitle file
		}
		if !f.wrote(sidecar) {
			if streams, err := detectEmbeddedSubtitles(video); err == nil {
				if _, hasText := pickTextSubtitleTrack(streams); hasText {
					continue // built-in text subtitles are timed for this exact file
				}
			}
		}
		if data := bestSubtitleFile(files, season, episode, knownEpisodes); data != nil && os.WriteFile(sidecar, data, 0644) == nil {
			f.written[sidecar] = key
			saved++
		}
	}
	return saved
}

// leadingEpisodePattern matches pack files numbered by episode alone
// ("01 Pilot.en.srt", "E01 - Pilot.srt", "Episode 1.srt").
var leadingEpisodePattern = regexp.MustCompile(`(?i)^\s*(?:e|ep|episode)?[ ._-]?(\d{1,3})(?:[ ._)\-]|$)`)

// subtitleFileEpisode works out which episode of season a subtitle file is
// for, from SubDL's index of the pack (knownEpisodes) or from its name.
// It returns 0 if it can't tell.
func subtitleFileEpisode(name string, season int, knownEpisodes map[string]int) int {
	if episode := knownEpisodes[name]; episode > 0 {
		return episode
	}
	var fileSeason, episode int
	if _, err := fmt.Sscanf(episodeCode(name), "S%02dE%02d", &fileSeason, &episode); err == nil {
		if fileSeason == season {
			return episode
		}
		return 0
	}
	if m := leadingEpisodePattern.FindStringSubmatch(name); m != nil {
		episode, _ = strconv.Atoi(m[1])
		return episode
	}
	return 0
}

// bestSubtitleFile picks the file for an episode out of a download, skipping
// "forced" files that only cover foreign-language lines. knownEpisodes maps
// file names to episodes from SubDL's index of the pack (may be nil).
func bestSubtitleFile(files map[string][]byte, season, episode int, knownEpisodes map[string]int) []byte {
	var best []byte
	var bestName string
	for name, data := range files {
		lower := strings.ToLower(name)
		if strings.Contains(lower, "forced") {
			continue
		}
		if subtitleFileEpisode(name, season, knownEpisodes) != episode && len(files) > 1 {
			continue
		}
		// Prefer the regular file over an SDH/hearing-impaired one, then the fuller one.
		isSDH := strings.Contains(lower, "sdh") || strings.Contains(lower, ".hi.")
		bestIsSDH := strings.Contains(strings.ToLower(bestName), "sdh") || strings.Contains(strings.ToLower(bestName), ".hi.")
		if best == nil || (bestIsSDH && !isSDH) || (isSDH == bestIsSDH && len(data) > len(best)) {
			best, bestName = data, name
		}
	}
	return best
}

// maxTermsPerVolumeFilter keeps each enable expression well under FFmpeg's
// expression parser limit (~100 terms; beyond that it fails with
// "Cannot allocate memory").
const maxTermsPerVolumeFilter = 50

// buildMuteFilter returns an audio filter chain that mutes every segment,
// split across chained volume filters so no single expression is too long.
func buildMuteFilter(segments []Segment) string {
	var filters []string
	for i := 0; i < len(segments); i += maxTermsPerVolumeFilter {
		end := min(i+maxTermsPerVolumeFilter, len(segments))
		var conditions []string
		for _, seg := range segments[i:end] {
			conditions = append(conditions, fmt.Sprintf("between(t,%.3f,%.3f)", seg.Start, seg.End))
		}
		filters = append(filters, fmt.Sprintf("volume=enable='%s':volume=0", strings.Join(conditions, "+")))
	}
	return strings.Join(filters, ",")
}

// generateFFmpegCommand creates an FFmpeg command to mute audio for the given segments
func generateFFmpegCommand(inputVideo, outputVideo string, segments []Segment) string {
	if len(segments) == 0 {
		return fmt.Sprintf("No segments to mute. Copying input to output: ffmpeg -i %q -c copy %q", inputVideo, outputVideo)
	}

	filter := buildMuteFilter(segments)

	// 0:V (capital) maps real video streams only, excluding attached-picture
	// streams like cover-art/thumbnails. Mapping those makes ffmpeg report
	// time=N/A, which freezes the progress bar at 0%.
	return fmt.Sprintf("ffmpeg -i %q -map 0:V -map 0:a -af %q -c:v copy -c:a aac %q", inputVideo, filter, outputVideo)
}

// pickPath opens a file (or folder) chooser and calls onPicked with the
// selected path. On macOS it uses the native open panel (sortable by Date
// Added, Modified, etc. in List view); elsewhere it uses Fyne's built-in dialog.
func (app *SwearKillerApp) pickPath(prompt string, chooseFolder bool, onPicked func(path string)) {
	if runtime.GOOS != "darwin" {
		var d *dialog.FileDialog
		if chooseFolder {
			d = dialog.NewFolderOpen(func(uri fyne.ListableURI, err error) {
				if err != nil || uri == nil {
					return
				}
				onPicked(uri.Path())
			}, app.myWindow)
		} else {
			d = dialog.NewFileOpen(func(reader fyne.URIReadCloser, err error) {
				if err != nil || reader == nil {
					return
				}
				defer reader.Close()
				onPicked(reader.URI().Path())
			}, app.myWindow)
		}
		d.Resize(fyne.NewSize(900, 600))
		d.Show()
		return
	}

	chooser := "choose file"
	if chooseFolder {
		chooser = "choose folder"
	}
	// osascript blocks until the panel closes, so run it off the UI thread.
	go func() {
		script := fmt.Sprintf(`on run argv
	activate
	return POSIX path of (%s with prompt (item 1 of argv))
end run`, chooser)
		output, err := exec.Command("osascript", "-e", script, prompt).Output()
		if err != nil {
			var exitErr *exec.ExitError
			// "User canceled" (-128) is a normal cancel, not an error.
			if errors.As(err, &exitErr) && strings.Contains(string(exitErr.Stderr), "-128") {
				return
			}
			fyne.Do(func() {
				app.log(fmt.Sprintf("Error opening file chooser: %v", err))
			})
			return
		}
		path := filepath.Clean(strings.TrimSpace(string(output)))
		fyne.Do(func() {
			onPicked(path)
		})
	}()
}

// handleVideoSelection processes video file selection and checks for embedded subtitles
func (app *SwearKillerApp) handleVideoSelection(videoPath string) {
	app.videoPath = videoPath
	app.videoLabel.SetText(fmt.Sprintf("Selected: %s", filepath.Base(videoPath)))

	// Check for a sidecar .srt with the same name as the video
	sidecarSRT := strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + ".srt"
	if _, err := os.Stat(sidecarSRT); err == nil {
		app.srtPath = sidecarSRT
		app.srtLabel.Importance = widget.SuccessImportance
		app.srtLabel.TextStyle = fyne.TextStyle{Bold: true}
		app.srtLabel.SetText(fmt.Sprintf("✅ Auto-loaded SRT: %s", filepath.Base(sidecarSRT)))
		app.srtLabel.Refresh()
		app.showSRTUploadOption()
		app.log(fmt.Sprintf("Auto-loaded matching subtitle: %s", filepath.Base(sidecarSRT)))
		app.updateProcessButton()
		return
	}

	// Check for embedded subtitles
	app.log("Checking for embedded subtitles...")
	streams, err := detectEmbeddedSubtitles(videoPath)
	if err != nil {
		app.log(fmt.Sprintf("Error checking for subtitles: %v", err))
		app.showSRTUploadOption()
		return
	}

	if len(streams) == 0 {
		app.log("No embedded subtitles found. Please upload an SRT file.")
		app.showSRTUploadOption()
		return
	}

	app.log(fmt.Sprintf("Found %d embedded subtitle stream(s):", len(streams)))
	for i, stream := range streams {
		app.log(fmt.Sprintf("  Track %d: %s", i+1, stream.Title))
	}
	app.showSubtitleSelectionDialog(streams)
}

// showSRTUploadOption shows the SRT upload button
func (app *SwearKillerApp) showSRTUploadOption() {
	app.srtButton.Show()
	app.srtLabel.Show()
}

// showSubtitleSelectionDialog shows a dialog to select subtitle source
func (app *SwearKillerApp) showSubtitleSelectionDialog(streams []SubtitleStream) {
	var options []string

	// Add embedded subtitle options with VLC-style formatting
	for i, stream := range streams {
		options = append(options, stream.Title)
		_ = i // Keep for mapping back to stream index
	}

	// Add manual upload option
	options = append(options, "📁 Upload SRT file manually")

	// Create selection dialog
	selectWidget := widget.NewSelect(options, func(selected string) {
		// Auto-close the dialog when selection is made
		// We'll handle this in the callback
	})

	content := container.NewVBox(
		widget.NewLabel("Choose subtitle source:"),
		selectWidget,
	)

	dialog := dialog.NewCustom("Subtitle Selection", "Cancel", content, app.myWindow)

	// Always leave the manual SRT upload button available once this dialog
	// closes, including when the user cancels without picking a track.
	dialog.SetOnClosed(func() {
		app.showSRTUploadOption()
	})

	// Override the select callback to auto-close dialog
	selectWidget.OnChanged = func(selected string) {
		dialog.Hide() // Close dialog immediately

		if selected == "📁 Upload SRT file manually" {
			app.showSRTUploadOption()
			return
		}

		// Find selected stream index
		for i, option := range options[:len(streams)] {
			if option == selected {
				app.extractAndUseEmbeddedSubtitle(streams[i])
				break
			}
		}
	}

	dialog.Show()
}

// extractAndUseEmbeddedSubtitle extracts and uses an embedded subtitle
func (app *SwearKillerApp) extractAndUseEmbeddedSubtitle(stream SubtitleStream) {
	videoDir := filepath.Dir(app.videoPath)
	srtPath := filepath.Join(videoDir, "extracted-srt.srt")

	app.log(fmt.Sprintf("🎬 Selected: %s", stream.Title))
	app.log(fmt.Sprintf("⚙️ Extracting subtitle track %d to %s...", stream.Index, srtPath))

	err := extractEmbeddedSubtitle(app.videoPath, stream.Index, srtPath)
	if err != nil {
		app.log(fmt.Sprintf("❌ Error extracting subtitle: %v", err))
		app.log("💡 Tip: Try using 'Upload SRT file manually' option")
		app.showSRTUploadOption()
		return
	}

	app.srtPath = srtPath
	app.srtLabel.SetText(fmt.Sprintf("Using extracted: %s (%s)", stream.Language, filepath.Base(srtPath)))
	app.log("✅ Subtitle extracted successfully!")
	app.updateProcessButton()
}

// log adds a message to the log text area
func (app *SwearKillerApp) log(message string) {
	if app.logText == nil {
		fmt.Printf("LOG: %s\n", message) // Fallback to console if UI not ready
		return
	}
	current := app.logText.Text
	if current != "" {
		current += "\n"
	}
	app.logText.SetText(current + message)

	// Auto-scroll to bottom to show latest content
	app.logText.CursorRow = len(strings.Split(app.logText.Text, "\n"))
}

// clearLog clears the log text area
func (app *SwearKillerApp) clearLog() {
	app.logText.SetText("")
}

// updateProcessButton enables/disables the process button based on required inputs
func (app *SwearKillerApp) updateProcessButton() {
	// Safety check for nil pointers
	if app.processBtn == nil || app.executeBtn == nil {
		return
	}

	var canProcess bool
	if app.autoOutput != nil && app.autoOutput.Checked {
		// If auto output is enabled, only need SRT and video files
		canProcess = app.srtPath != "" && app.videoPath != ""
		if canProcess {
			// Auto-generate output path
			app.generateAutoOutputPath()
		}
	} else {
		// Manual output selection required
		canProcess = app.srtPath != "" && app.videoPath != "" && app.outputPath != ""
	}

	// Wrap UI updates in fyne.Do to ensure they run on the main thread
	fyne.Do(func() {
		if canProcess {
			app.processBtn.Enable()
		} else {
			app.processBtn.Disable()
		}

		// Enable execute button only if we have a command
		if app.lastCommand != "" && canProcess {
			app.executeBtn.Enable()
		} else {
			app.executeBtn.Disable()
		}
	})
}

// cleanOutputPath returns where a video's clean copy goes: the same folder,
// with "-CLEAN" added to the name and an .mp4 extension.
func cleanOutputPath(videoPath string) string {
	return strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + "-CLEAN.mp4"
}

// generateAutoOutputPath creates output path based on input video with "-CLEAN" suffix
func (app *SwearKillerApp) generateAutoOutputPath() {
	if app.videoPath == "" || app.outputLabel == nil {
		return
	}

	app.outputPath = cleanOutputPath(app.videoPath)
	cleanFilename := filepath.Base(app.outputPath)

	// Update the label on the main thread
	fyne.Do(func() {
		app.outputLabel.SetText(fmt.Sprintf("Output: %s", cleanFilename))
	})
}

// processVideo runs the swear killing process
func (app *SwearKillerApp) processVideo() {
	app.clearLog()
	app.log("Starting swear killer process...")

	// Parse offset
	offsetStr := app.offsetEntry.Text
	if offsetStr == "" {
		app.offset = 0.0
	} else {
		var err error
		app.offset, err = strconv.ParseFloat(offsetStr, 64)
		if err != nil {
			app.log(fmt.Sprintf("Error: Invalid offset value: %v", err))
			return
		}
	}

	app.log(fmt.Sprintf("Using offset: %.1f seconds", app.offset))
	app.log(fmt.Sprintf("Processing SRT: %s", app.srtPath))
	app.log(fmt.Sprintf("Input video: %s", app.videoPath))
	app.log(fmt.Sprintf("Output video: %s", app.outputPath))

	cues, err := app.findSwearTimestamps(app.srtPath, app.swears, app.offset)
	if err != nil {
		app.log(fmt.Sprintf("Error processing SRT file: %v", err))
		return
	}

	app.log(fmt.Sprintf("Found %d subtitle lines with swears", len(cues)))

	if !app.wordLevelMute.Checked || len(cues) == 0 {
		app.finishProcessing(wholeLineSegments(cues))
		return
	}

	if problem := whisperSetupProblem(); problem != "" {
		modelPath := whisperModelPath()
		app.log(fmt.Sprintf("Word-level muting is unavailable (%s), so whole subtitle lines will be muted.\n"+
			"To enable it, run these in Terminal:\n  brew install whisper-cpp\n  mkdir -p %q && curl -L -o %q %s",
			problem, filepath.Dir(modelPath), modelPath, whisperModelURL))
		app.finishProcessing(wholeLineSegments(cues))
		return
	}

	app.processBtn.Disable()
	app.executeBtn.Disable()
	app.progressBar.Show()
	app.progressLabel.SetText(fmt.Sprintf("Listening to %d lines to find exactly when each swear is said...", len(cues)))
	app.progressLabel.Show()

	videoPath := app.videoPath
	patterns := compileSwearPatterns(app.swears)
	go func() {
		segments, pinpointed, err := pinpointSwearSegments(videoPath, cues, patterns)
		fyne.Do(func() {
			app.progressBar.Hide()
			app.progressLabel.Hide()
			if err != nil {
				app.log(fmt.Sprintf("Speech recognition failed, muting whole subtitle lines instead: %v", err))
				segments = wholeLineSegments(cues)
			} else {
				app.log(fmt.Sprintf("Pinpointed the swears in %d of %d lines; muting the whole line for the other %d (swear not clearly heard)",
					pinpointed, len(cues), len(cues)-pinpointed))
			}
			app.finishProcessing(segments)
		})
	}()
}

// finishProcessing merges the mute segments and generates the FFmpeg command
func (app *SwearKillerApp) finishProcessing(segments []Segment) {
	// Merge overlapping segments
	mergedSegments := mergeSegments(segments)
	app.log(fmt.Sprintf("Merged to %d segments", len(mergedSegments)))

	// Generate FFmpeg command
	ffmpegCmd := generateFFmpegCommand(app.videoPath, app.outputPath, mergedSegments)
	app.lastCommand = ffmpegCmd
	app.lastSegments = mergedSegments
	app.log("\n=== GENERATED FFMPEG COMMAND ===")
	if ffmpegCmd == "" {
		app.log("ERROR: Generated command is empty!")
	} else {
		app.log(ffmpegCmd)
	}
	app.log("=====================================")
	app.log("\nClick 'Execute FFmpeg' to run the command automatically!")
	app.updateProcessButton()
}

// executeFFmpeg runs the generated FFmpeg command
func (app *SwearKillerApp) executeFFmpeg() {
	// Add safety checks
	if app.progressBar == nil || app.processBtn == nil || app.executeBtn == nil {
		app.log("Error: UI components not initialized")
		return
	}

	if app.lastCommand == "" {
		app.log("Error: No FFmpeg command to execute")
		return
	}

	app.log("\n=== Executing FFmpeg Command ===")
	app.log("Starting video processing...")

	app.progressBar.Show()

	// Disable buttons during execution
	app.processBtn.Disable()
	app.executeBtn.Disable()

	// Check if input files exist first
	if _, err := os.Stat(app.videoPath); os.IsNotExist(err) {
		app.log(fmt.Sprintf("Error: Input video file does not exist: %s", app.videoPath))
		return
	}

	// Check if output directory exists and is writable
	outputDir := filepath.Dir(app.outputPath)
	if _, err := os.Stat(outputDir); os.IsNotExist(err) {
		app.log(fmt.Sprintf("Error: Output directory does not exist: %s", outputDir))
		return
	}

	if len(app.lastSegments) == 0 {
		app.log("No swear segments to mute - nothing to do. Click 'Generate FFmpeg Command' first.")
		app.progressBar.Hide()
		app.enableButtons()
		return
	}

	args := ffmpegCleanArgs(app.videoPath, app.outputPath, app.lastSegments)
	app.log(fmt.Sprintf("Running: ffmpeg %s", strings.Join(args, " ")))

	// Get video duration for progress calculation
	duration, err := getVideoDuration(app.videoPath)
	if err != nil {
		app.log(fmt.Sprintf("Warning: Could not get video duration: %v", err))
		duration = 0 // Fall back to spinner
	}

	if duration > 0 {
		app.log(fmt.Sprintf("📹 Video duration: %.1f minutes", duration/60))
		app.progressBar.Hide()
		app.realProgressBar.SetValue(0)
		app.realProgressBar.Show()
		app.progressLabel.Show()
		app.progressLabel.SetText("Preparing to process video...")
	} else {
		app.log("⏳ Processing video... This may take several minutes depending on video length.")
	}

	outputPath := app.outputPath
	go func() {
		err := runFFmpeg(args, duration, func(fraction, remaining float64) {
			fyne.Do(func() {
				app.realProgressBar.SetValue(fraction)
				app.progressLabel.SetText(fmt.Sprintf("Processing: %.1f%% complete (%.1fs remaining)", fraction*100, remaining))
			})
		})
		fyne.Do(func() {
			app.progressBar.Hide()
			app.realProgressBar.Hide()
			app.progressLabel.Hide()
			if err != nil {
				app.log(fmt.Sprintf("❌ Error executing FFmpeg: %v", err))
			} else {
				app.log("✅ Video processing completed successfully!")
				app.log(fmt.Sprintf("📁 Clean video saved to: %s", outputPath))
				app.log("🎉 You can now play your clean video!")
			}
			app.enableButtons()
		})
	}()
}

// ffmpegCleanArgs builds ffmpeg arguments that copy the video untouched and
// re-encode the audio with every segment muted.
func ffmpegCleanArgs(inputVideo, outputVideo string, segments []Segment) []string {
	args := []string{
		"-i", inputVideo,
		"-map", "0:V", "-map", "0:a", // Keep real video (0:V excludes cover-art) and all audio
	}
	if len(segments) > 0 {
		args = append(args, "-af", buildMuteFilter(segments))
	}
	return append(args,
		"-c:v", "copy",
		"-c:a", "aac", // Re-encode audio (required by the volume filter)
		"-y", // Overwrite output file if it exists
		outputVideo,
	)
}

// runFFmpeg runs ffmpeg, calling onProgress with the fraction done (0-1) and
// seconds remaining when duration is known. On failure, the error includes the
// last lines of ffmpeg's output.
func runFFmpeg(args []string, duration float64, onProgress func(fraction, remaining float64)) error {
	cmd := exec.Command("ffmpeg", append([]string{"-nostats", "-progress", "pipe:1"}, args...)...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("setting up progress pipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting FFmpeg: %v", err)
	}

	// Always drain stdout, even when duration is unknown: if the progress pipe
	// isn't read, its buffer fills and FFmpeg blocks forever (stuck at 0%).
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		if duration <= 0 {
			continue
		}
		if currentTime, found := parseFFmpegProgress(scanner.Text()); found {
			onProgress(min(currentTime/duration, 1), max(duration-currentTime, 0))
		}
	}

	if err := cmd.Wait(); err != nil {
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		lines = lines[max(0, len(lines)-10):]
		return fmt.Errorf("%v\n\n📋 FFmpeg error details (last %d lines):\n%s", err, len(lines), strings.Join(lines, "\n"))
	}
	return nil
}

// videoExtensions are the file types a folder scan treats as videos.
var videoExtensions = map[string]bool{".mkv": true, ".mp4": true, ".m4v": true, ".avi": true, ".mov": true}

// episodeCodePattern matches episode numbering like "S01E03" or "s1e3".
var episodeCodePattern = regexp.MustCompile(`(?i)(?:^|[^a-z])s(\d{1,2})\s?e(\d{1,3})`)

// textSubtitleCodecs are subtitle formats that can be converted to SRT.
// Image-based formats (Blu-ray PGS, DVD VobSub) are pictures of text and can't.
var textSubtitleCodecs = map[string]bool{"subrip": true, "srt": true, "ass": true, "ssa": true, "mov_text": true, "webvtt": true, "text": true}

// episodeCode returns a normalized episode code like "S01E03", or "" if none.
func episodeCode(name string) string {
	m := episodeCodePattern.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	season, _ := strconv.Atoi(m[1])
	episode, _ := strconv.Atoi(m[2])
	return fmt.Sprintf("S%02dE%02d", season, episode)
}

// isCleanOutput reports whether a file is one of our own outputs.
func isCleanOutput(name string) bool {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	return strings.HasSuffix(base, "-CLEAN") || strings.HasSuffix(base, "-CLEAN.partial")
}

// naturalLess compares paths so embedded numbers sort numerically
// ("Season 2" before "Season 10", "E9" before "E10").
func naturalLess(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	digitRun := func(s string) int {
		n := 0
		for n < len(s) && s[n] >= '0' && s[n] <= '9' {
			n++
		}
		return n
	}
	for a != "" && b != "" {
		aDigits, bDigits := digitRun(a), digitRun(b)
		if aDigits > 0 && bDigits > 0 {
			aNum, bNum := strings.TrimLeft(a[:aDigits], "0"), strings.TrimLeft(b[:bDigits], "0")
			if len(aNum) != len(bNum) {
				return len(aNum) < len(bNum)
			}
			if aNum != bNum {
				return aNum < bNum
			}
			a, b = a[aDigits:], b[bDigits:]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

// findEpisodes returns every video under root in season/episode order. If any
// videos have episode numbers (S01E01), videos without one (featurettes,
// extras) are left out and counted in skippedExtras.
func findEpisodes(root string) (episodes []string, skippedExtras int, err error) {
	var videos []string
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(entry.Name(), ".") && path != root {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.IsDir() || !videoExtensions[strings.ToLower(filepath.Ext(path))] || isCleanOutput(entry.Name()) {
			return nil
		}
		videos = append(videos, path)
		if episodeCode(entry.Name()) != "" {
			episodes = append(episodes, path)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if len(episodes) == 0 {
		episodes = videos
	}
	sort.Slice(episodes, func(i, j int) bool { return naturalLess(episodes[i], episodes[j]) })
	return episodes, len(videos) - len(episodes), nil
}

// findSidecarSRT looks next to a video for its .srt: one named like the video
// ("Episode.srt", "Episode.en.srt"), or one with the same episode code, as
// downloaded subtitles often have different names ("Show.S01E03.WEB.srt").
func findSidecarSRT(videoPath string) string {
	dir := filepath.Dir(videoPath)
	base := strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))
	if exact := filepath.Join(dir, base+".srt"); fileExists(exact) {
		return exact
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	code := episodeCode(base)
	var sameEpisode []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), ".srt") {
			continue
		}
		if strings.HasPrefix(name, base+".") {
			return filepath.Join(dir, name)
		}
		if code != "" && episodeCode(name) == code {
			sameEpisode = append(sameEpisode, filepath.Join(dir, name))
		}
	}
	if len(sameEpisode) == 1 {
		return sameEpisode[0]
	}
	return ""
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// pickTextSubtitleTrack picks the embedded track to read swears from: a
// text-based, full-dialogue (not forced) track, preferring English.
func pickTextSubtitleTrack(streams []SubtitleStream) (SubtitleStream, bool) {
	var fallback *SubtitleStream
	for i, stream := range streams {
		if !textSubtitleCodecs[stream.Codec] || stream.Forced {
			continue
		}
		switch strings.ToLower(stream.Language) {
		case "eng", "en":
			return stream, true
		case "", "und":
			if fallback == nil {
				fallback = &streams[i]
			}
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return SubtitleStream{}, false
}

// noSubtitlesError means a video has no usable subtitles, which downloading
// some can fix.
type noSubtitlesError struct{ message string }

func (e noSubtitlesError) Error() string { return e.message }

// findEpisodeSubtitles returns an SRT for the video: a sidecar .srt if there
// is one, otherwise its built-in text subtitles extracted into tempDir.
func findEpisodeSubtitles(videoPath, tempDir string) (srtPath, source string, err error) {
	const howToFix = "To fix it, add a free SubDL API key in Settings to download subtitles automatically, or put a downloaded .srt next to the video (named like the video, or containing its episode code like S01E03), then run the folder again. Finished episodes are skipped."
	if sidecar := findSidecarSRT(videoPath); sidecar != "" {
		return sidecar, "subtitle file " + filepath.Base(sidecar), nil
	}
	streams, err := detectEmbeddedSubtitles(videoPath)
	if err != nil {
		return "", "", fmt.Errorf("couldn't read the video's subtitle tracks (%v). Is it a valid video file?", err)
	}
	track, found := pickTextSubtitleTrack(streams)
	if !found {
		if len(streams) == 0 {
			return "", "", noSubtitlesError{"no subtitles found: no .srt next to the video and none built in. " + howToFix}
		}
		return "", "", noSubtitlesError{"the built-in subtitles are image-based (Blu-ray/DVD) or forced-only, so they can't be read as text. " + howToFix}
	}
	srtPath = filepath.Join(tempDir, "subtitles.srt")
	if err := extractEmbeddedSubtitle(videoPath, track.Index, srtPath); err != nil {
		return "", "", fmt.Errorf("couldn't extract built-in subtitle track %q (%v). %s", track.Title, err, howToFix)
	}
	return srtPath, "built-in subtitle track " + track.Title, nil
}

// cleanEpisode finds the swears in one video and writes its clean copy to
// outputPath. FFmpeg writes to a ".partial" file that's only renamed once
// finished, so quitting mid-way never leaves a half-done "-CLEAN" file that a
// later run would mistake for finished.
//
// Subtitles that didn't come from the video itself are checked against the
// audio first: small timing differences are fixed, and subtitles that don't
// line up are replaced with the next SubDL download (fetcher may be nil).
func (app *SwearKillerApp) cleanEpisode(videoPath, outputPath string, swears []string, offset float64, isWordLevel bool,
	fetcher *subtitleFetcher, logf func(string), onProgress func(fraction, remaining float64)) error {
	tempDir, err := os.MkdirTemp("", "swear-killer-episode-")
	if err != nil {
		return fmt.Errorf("creating temp folder: %v", err)
	}
	defer os.RemoveAll(tempDir)

	srtPath, source, err := findEpisodeSubtitles(videoPath, tempDir)
	var missing noSubtitlesError
	if errors.As(err, &missing) && fetcher != nil {
		srtPath, err = fetcher.fetch(videoPath, logf)
		source = "downloaded from SubDL, saved as " + filepath.Base(srtPath)
	}
	if err != nil {
		return err
	}
	logf("Subtitles: " + source)

	allCues, err := parseSRTFile(srtPath)
	if err != nil {
		return err
	}
	allCues = shiftCues(allCues, offset)
	isBuiltIn := strings.HasPrefix(source, "built-in")
	if problem := whisperSetupProblem(); !isBuiltIn && problem != "" {
		logf(fmt.Sprintf("⚠️ Can't check that the subtitles match the audio (%s)", problem))
	}
	for !isBuiltIn && whisperSetupProblem() == "" {
		fix, matched, heard, isMatch, err := measureSubtitleOffset(videoPath, allCues)
		if err != nil {
			logf(fmt.Sprintf("⚠️ Couldn't check that the subtitles match the audio: %v", err))
			break
		}
		if isMatch {
			if fix != 0 {
				logf(fmt.Sprintf("Subtitles were %.1fs %s; corrected (%d of %d clearly heard lines matched)", math.Abs(fix), map[bool]string{true: "early", false: "late"}[fix > 0], matched, heard))
				allCues = shiftCues(allCues, fix)
			} else {
				logf(fmt.Sprintf("Subtitles match the audio (%d of %d clearly heard lines)", matched, heard))
			}
			break
		}
		if fetcher == nil || !fetcher.wrote(srtPath) {
			return fmt.Errorf("the subtitles (%s) don't match this video's audio: only %d of %d clearly heard lines lined up. "+
				"They're probably for a different release, cut, or frame rate. Replace the .srt with one made for this release", filepath.Base(srtPath), matched, heard)
		}
		logf(fmt.Sprintf("❌ These subtitles don't match the audio (%d of %d clearly heard lines lined up); trying another", matched, heard))
		if srtPath, err = fetcher.fetch(videoPath, logf); err != nil {
			return err
		}
		if allCues, err = parseSRTFile(srtPath); err != nil {
			return err
		}
		allCues = shiftCues(allCues, offset)
	}

	cues := app.swearCues(allCues, swears, 0)
	logf(fmt.Sprintf("Found %d subtitle lines with swears", len(cues)))

	segments := wholeLineSegments(cues)
	if isWordLevel && len(cues) > 0 {
		heard, pinpointed, err := pinpointSwearSegments(videoPath, cues, compileSwearPatterns(swears))
		if err != nil {
			logf(fmt.Sprintf("Speech recognition failed, muting whole subtitle lines instead: %v", err))
		} else {
			segments = heard
			logf(fmt.Sprintf("Pinpointed the swears in %d of %d lines (whole line muted for the rest)", pinpointed, len(cues)))
		}
	}
	segments = mergeSegments(segments)

	duration, err := getVideoDuration(videoPath)
	if err != nil {
		duration = 0 // progress bar just won't move
	}
	ext := filepath.Ext(outputPath)
	partialPath := strings.TrimSuffix(outputPath, ext) + ".partial" + ext
	if err := runFFmpeg(ffmpegCleanArgs(videoPath, partialPath, segments), duration, onProgress); err != nil {
		os.Remove(partialPath)
		return err
	}
	return os.Rename(partialPath, outputPath)
}

// chooseFolderToClean asks for a show's folder and starts cleaning it.
func (app *SwearKillerApp) chooseFolderToClean() {
	app.pickPath("Choose a show's folder (its season folders are included)", true, app.confirmCleanFolder)
}

// confirmCleanFolder lists the episodes found under root and, once confirmed,
// cleans those that don't have a "-CLEAN" copy yet.
func (app *SwearKillerApp) confirmCleanFolder(root string) {
	episodes, skippedExtras, err := findEpisodes(root)
	if err != nil {
		dialog.ShowError(fmt.Errorf("couldn't scan %s: %v", root, err), app.myWindow)
		return
	}
	var todo []string
	for _, episode := range episodes {
		if !fileExists(cleanOutputPath(episode)) {
			todo = append(todo, episode)
		}
	}

	app.clearLog()
	app.log(fmt.Sprintf("Folder: %s", root))
	app.log(fmt.Sprintf("Found %d episodes: %d already cleaned, %d to do", len(episodes), len(episodes)-len(todo), len(todo)))
	if skippedExtras > 0 {
		app.log(fmt.Sprintf("Ignoring %d other videos without an episode number like S01E01 (featurettes, extras)", skippedExtras))
	}
	if len(todo) == 0 {
		dialog.ShowInformation("Nothing to Clean", "Every video in this folder already has a -CLEAN copy.", app.myWindow)
		return
	}
	relative := func(path string) string {
		if rel, err := filepath.Rel(root, path); err == nil {
			return rel
		}
		return path
	}
	for i, episode := range todo {
		app.log(fmt.Sprintf("  %d. %s", i+1, relative(episode)))
	}

	message := widget.NewLabel(fmt.Sprintf("Clean %d videos, in order, from:\n%s\n\nto:\n%s\n\n"+
		"Each clean copy is saved next to its original with \"-CLEAN\" added to the name. "+
		"If one fails, you'll be asked whether to skip it or stop.",
		len(todo), relative(todo[0]), relative(todo[len(todo)-1])))
	message.Wrapping = fyne.TextWrapWord
	confirm := dialog.NewCustomConfirm("Clean Whole Folder", "Start", "Cancel", message, func(isConfirmed bool) {
		if isConfirmed {
			app.cleanFolder(root, todo)
		}
	}, app.myWindow)
	confirm.Resize(fyne.NewSize(560, 0))
	confirm.Show()
}

// cleanFolder cleans each episode in order on a background goroutine.
func (app *SwearKillerApp) cleanFolder(root string, episodes []string) {
	offset := 0.0
	if text := strings.TrimSpace(app.offsetEntry.Text); text != "" {
		var err error
		if offset, err = strconv.ParseFloat(text, 64); err != nil {
			dialog.ShowError(fmt.Errorf("the time offset %q isn't a number", text), app.myWindow)
			return
		}
	}
	isWordLevel := app.wordLevelMute.Checked
	if problem := whisperSetupProblem(); isWordLevel && problem != "" {
		app.log(fmt.Sprintf("Word-level muting is unavailable (%s), so whole subtitle lines will be muted.", problem))
		isWordLevel = false
	}
	swears := append([]string(nil), app.swears...)
	var fetcher *subtitleFetcher
	if app.subdlAPIKey != "" {
		fetcher = newSubtitleFetcher(app.subdlAPIKey)
	} else {
		app.log("No SubDL API key in Settings, so missing subtitles won't be downloaded.")
	}
	app.setFolderRunning(true)

	go func() {
		var cleaned int
		var skipped []string
		isStopped := false
		for i, video := range episodes {
			name, _ := filepath.Rel(root, video)
			status := fmt.Sprintf("Video %d of %d: %s", i+1, len(episodes), filepath.Base(video))
			logf := func(message string) { fyne.Do(func() { app.log("   " + message) }) }
			fyne.Do(func() {
				app.log(fmt.Sprintf("\n▶ %d/%d  %s", i+1, len(episodes), name))
				app.realProgressBar.SetValue(0)
				app.progressLabel.SetText(status + "\nFinding swears...")
			})

			outputPath := cleanOutputPath(video)
			err := app.cleanEpisode(video, outputPath, swears, offset, isWordLevel, fetcher, logf, func(fraction, remaining float64) {
				fyne.Do(func() {
					app.realProgressBar.SetValue(fraction)
					app.progressLabel.SetText(fmt.Sprintf("%s\nMuting: %.0f%% (%.0fs left)", status, fraction*100, remaining))
				})
			})
			if err == nil {
				cleaned++
				logf("✅ Saved " + filepath.Base(outputPath))
				continue
			}
			logf(fmt.Sprintf("❌ Failed: %v", err))
			if !app.askToSkipFailedEpisode(name, err) {
				isStopped = true
				break
			}
			skipped = append(skipped, name)
		}

		summary := fmt.Sprintf("Cleaned %d of %d videos.", cleaned, len(episodes))
		if len(skipped) > 0 {
			summary += fmt.Sprintf(" Skipped %d (see the log).", len(skipped))
		}
		if fetcher != nil && fetcher.downloads > 0 {
			summary += fmt.Sprintf(" Used %d SubDL downloads.", fetcher.downloads)
		}
		if isStopped {
			summary = "Stopped after a failure. " + summary + " Run the folder again to resume; finished videos are skipped."
		}
		fyne.CurrentApp().SendNotification(fyne.NewNotification("Swear Killer finished", summary))
		fyne.Do(func() {
			app.log("\n=== " + summary)
			for _, name := range skipped {
				app.log("   Skipped: " + name)
			}
			app.setFolderRunning(false)
			dialog.ShowInformation("Folder Done", summary, app.myWindow)
		})
	}()
}

// askToSkipFailedEpisode alerts the user that a video failed and blocks until
// they choose to skip it and continue (true) or stop (false).
func (app *SwearKillerApp) askToSkipFailedEpisode(name string, err error) bool {
	fyne.CurrentApp().SendNotification(fyne.NewNotification("Swear Killer needs you", name+" couldn't be cleaned"))
	answer := make(chan bool, 1)
	fyne.Do(func() {
		// FFmpeg failures carry many lines of detail; those are in the log.
		reason := strings.SplitN(err.Error(), "\n", 2)[0]
		message := widget.NewLabel(fmt.Sprintf("%s\n\n%s", name, reason))
		message.Wrapping = fyne.TextWrapWord
		d := dialog.NewCustomConfirm("Video Failed", "Skip & Continue", "Stop", message, func(shouldSkip bool) {
			answer <- shouldSkip
		}, app.myWindow)
		d.Resize(fyne.NewSize(560, 0))
		d.Show()
		app.myWindow.RequestFocus()
	})
	return <-answer
}

// setFolderRunning locks the controls while a folder is being cleaned.
func (app *SwearKillerApp) setFolderRunning(isRunning bool) {
	for _, button := range []*widget.Button{app.folderButton, app.videoButton, app.srtButton, app.settingsBtn} {
		if isRunning {
			button.Disable()
		} else {
			button.Enable()
		}
	}
	if isRunning {
		app.processBtn.Disable()
		app.executeBtn.Disable()
		app.realProgressBar.SetValue(0)
		app.realProgressBar.Show()
		app.progressLabel.Show()
		return
	}
	app.realProgressBar.Hide()
	app.progressLabel.Hide()
	app.updateProcessButton()
}

// enableButtons re-enables the buttons after execution
func (app *SwearKillerApp) enableButtons() {
	app.updateProcessButton()
}

// getVideoDuration gets the total duration of the video in seconds
func getVideoDuration(videoPath string) (float64, error) {
	cmd := exec.Command("ffprobe", "-v", "quiet", "-show_entries", "format=duration", "-of", "csv=p=0", videoPath)
	output, err := cmd.Output()
	if err != nil {
		return 0, err
	}

	durationStr := strings.TrimSpace(string(output))

	// Handle "N/A" or empty output from ffprobe
	if durationStr == "" || durationStr == "N/A" {
		return 0, fmt.Errorf("duration not available")
	}

	duration, err := strconv.ParseFloat(durationStr, 64)
	if err != nil {
		return 0, fmt.Errorf("failed to parse duration '%s': %v", durationStr, err)
	}

	return duration, nil
}

var (
	outTimeUsRegex = regexp.MustCompile(`out_time_us=(\d+)`)
	outTimeRegex   = regexp.MustCompile(`out_time=(\d+):(\d+):(\d+)\.(\d+)`)
)

// parseFFmpegProgress parses FFmpeg progress output and returns current time in seconds
func parseFFmpegProgress(line string) (float64, bool) {
	// Prefer "out_time_us=" (microseconds) when present (ffmpeg >= 5.1)
	if strings.Contains(line, "out_time_us=") {
		matches := outTimeUsRegex.FindStringSubmatch(line)
		if len(matches) == 2 {
			microseconds, err := strconv.ParseInt(matches[1], 10, 64)
			if err == nil {
				return float64(microseconds) / 1000000.0, true
			}
		}
	}

	// Fall back to "out_time=HH:MM:SS.ffffff", emitted by every ffmpeg version.
	// This is what keeps progress working on older ffmpeg builds that don't
	// emit out_time_us at all (otherwise the bar sits frozen at 0%).
	if strings.Contains(line, "out_time=") {
		matches := outTimeRegex.FindStringSubmatch(line)
		if len(matches) == 5 {
			h, _ := strconv.Atoi(matches[1])
			m, _ := strconv.Atoi(matches[2])
			s, _ := strconv.Atoi(matches[3])
			frac, _ := strconv.ParseFloat("0."+matches[4], 64)
			return float64(h*3600+m*60+s) + frac, true
		}
	}

	return 0, false
}

// Settings structure for saving/loading configuration
type Settings struct {
	SwearWords  []string `json:"swear_words"`
	SubDLAPIKey string   `json:"subdl_api_key,omitempty"`
}

// getSettingsPath returns the path to the settings file
func getSettingsPath() string {
	homeDir, _ := os.UserHomeDir()
	return filepath.Join(homeDir, ".swear-killer-settings.json")
}

// loadSettings loads swear words from settings file
func (app *SwearKillerApp) loadSettings() {
	settingsPath := getSettingsPath()
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		// Use default swear words if no settings file exists
		return
	}

	var settings Settings
	if err := json.Unmarshal(data, &settings); err != nil {
		return
	}

	if len(settings.SwearWords) > 0 {
		app.swears = settings.SwearWords
	}
	app.subdlAPIKey = settings.SubDLAPIKey
}

// saveSettings saves current swear words to settings file
func (app *SwearKillerApp) saveSettings() error {
	settings := Settings{
		SwearWords:  app.swears,
		SubDLAPIKey: app.subdlAPIKey,
	}

	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}

	settingsPath := getSettingsPath()
	// Owner-only: the file holds the SubDL API key.
	if err := os.WriteFile(settingsPath, data, 0600); err != nil {
		return err
	}
	return os.Chmod(settingsPath, 0600)
}

// showSettings displays the settings dialog
func (app *SwearKillerApp) showSettings() {
	// Create a large text area for editing swear words
	swearText := widget.NewMultiLineEntry()
	swearText.SetText(strings.Join(app.swears, "\n"))
	swearText.Resize(fyne.NewSize(400, 300))

	// Instructions label
	instructions := widget.NewLabel("Edit swear words (one per line):")

	// Scroll container for the text area
	scroll := container.NewScroll(swearText)
	scroll.SetMinSize(fyne.NewSize(400, 300))

	subdlKeyEntry := widget.NewPasswordEntry()
	subdlKeyEntry.SetText(app.subdlAPIKey)
	subdlKeyEntry.SetPlaceHolder("Paste your SubDL API key")
	keyPage, _ := url.Parse(subdlKeyPage)
	subdlSection := container.NewVBox(
		widget.NewLabel("SubDL API key (downloads missing subtitles during folder runs):"),
		subdlKeyEntry,
		widget.NewHyperlink("Get a free key at subdl.com/panel/api", keyPage),
		widget.NewSeparator(),
	)

	// Buttons
	saveBtn := widget.NewButton("Save", func() {
		app.subdlAPIKey = strings.TrimSpace(subdlKeyEntry.Text)
		// Parse the text and update swear words
		text := strings.TrimSpace(swearText.Text)
		if text == "" {
			app.swears = []string{}
		} else {
			lines := strings.Split(text, "\n")
			app.swears = []string{}
			for _, line := range lines {
				word := strings.TrimSpace(line)
				if word != "" {
					app.swears = append(app.swears, word)
				}
			}
		}

		// Save to file
		if err := app.saveSettings(); err != nil {
			dialog.ShowError(err, app.myWindow)
		} else {
			dialog.ShowInformation("Settings Saved",
				fmt.Sprintf("Saved %d swear words to settings", len(app.swears)),
				app.myWindow)
		}
	})

	resetBtn := widget.NewButton("Reset to Defaults", func() {
		// Reset to default swear words
		app.swears = []string{"asshole", "cunt", "shit", "fuck", "fucker", "mother fucker", "bullshit", "fucking", "shithead", "cock", "jesus", "christ", "jesus christ", "goddammit", "goddamn", "god damn", "bitch", "dickhead"}
		swearText.SetText(strings.Join(app.swears, "\n"))
	})

	cancelBtn := widget.NewButton("Cancel", func() {
		// Just close the dialog - no changes
	})

	buttonContainer := container.NewHBox(saveBtn, resetBtn, cancelBtn)

	content := container.NewVBox(
		subdlSection,
		instructions,
		scroll,
		buttonContainer,
	)

	// Create and show dialog
	settingsDialog := dialog.NewCustom("Swear Words Settings", "Close", content, app.myWindow)
	settingsDialog.Resize(fyne.NewSize(500, 560))
	settingsDialog.Show()
}

func main() {
	myApp := app.NewWithID("com.swear-killer.app")
	myApp.SetIcon(nil) // You can add an icon later

	myWindow := myApp.NewWindow("Swear Killer")
	myWindow.Resize(fyne.NewSize(700, 750)) // Make window narrower but taller

	// Initialize app state
	swearApp := &SwearKillerApp{
		// Default swear words
		swears:   []string{"asshole", "cunt", "shit", "fuck", "fucker", "mother fucker", "bullshit", "fucking", "shithead", "cock", "jesus", "christ", "jesus christ", "goddammit", "goddamn", "god damn", "bitch", "dickhead"},
		myWindow: myWindow,
	}

	// Load saved settings (will override defaults if settings file exists)
	swearApp.loadSettings()

	// Create UI elements
	title := widget.NewLabelWithStyle("Swear Killer", fyne.TextAlignCenter, fyne.TextStyle{Bold: true})

	// SRT file selection (initially hidden)
	swearApp.srtLabel = widget.NewLabel("Subtitle source will be determined after video selection")
	swearApp.srtButton = widget.NewButton("Select SRT File", func() {
		swearApp.pickPath("Select SRT File", false, func(path string) {
			swearApp.srtPath = path
			swearApp.srtLabel.Importance = widget.MediumImportance
			swearApp.srtLabel.TextStyle = fyne.TextStyle{}
			swearApp.srtLabel.SetText(fmt.Sprintf("SRT: %s", filepath.Base(path)))
			swearApp.srtLabel.Refresh()
			swearApp.updateProcessButton()
		})
	})
	swearApp.srtButton.Hide() // Initially hidden

	// Video file selection
	swearApp.videoLabel = widget.NewLabel("No video file selected")
	swearApp.videoButton = widget.NewButton("Select Video File", func() {
		swearApp.pickPath("Select Video File", false, swearApp.handleVideoSelection)
	})

	swearApp.folderButton = widget.NewButton("Clean Whole Folder (TV Show Seasons)...", swearApp.chooseFolderToClean)

	// Output file selection
	swearApp.outputLabel = widget.NewLabel("Output will be auto-generated")
	outputButton := widget.NewButton("Select Output Location", func() {
		d := dialog.NewFileSave(func(writer fyne.URIWriteCloser, err error) {
			if err != nil || writer == nil {
				return
			}
			defer writer.Close()
			outputPath := writer.URI().Path()

			// Ensure the output file has a proper extension
			validExtensions := []string{".mp4", ".mkv", ".avi", ".mov", ".webm", ".flv", ".wmv", ".m4v", ".3gp"}
			hasValidExtension := false
			lowerPath := strings.ToLower(outputPath)

			for _, ext := range validExtensions {
				if strings.HasSuffix(lowerPath, ext) {
					hasValidExtension = true
					break
				}
			}

			if !hasValidExtension {
				outputPath += ".mp4" // Default to MP4 if no valid extension
			}

			swearApp.outputPath = outputPath
			swearApp.outputLabel.SetText(fmt.Sprintf("Output: %s", writer.URI().Name()))
			swearApp.updateProcessButton()
		}, myWindow)
		d.Resize(fyne.NewSize(900, 600))
		d.Show()
	})

	// Auto output checkbox (defined after outputButton)
	swearApp.autoOutput = widget.NewCheck("Auto-generate output filename (adds '-CLEAN.mp4')", func(checked bool) {
		if checked {
			outputButton.Disable()
			swearApp.outputLabel.SetText("Output will be auto-generated")
		} else {
			outputButton.Enable()
			swearApp.outputLabel.SetText("No output file selected")
			swearApp.outputPath = ""
		}
		swearApp.updateProcessButton()
	})
	swearApp.autoOutput.SetChecked(true) // Default to auto-generate
	outputButton.Disable()               // Start disabled since auto-generate is default

	// Offset control
	offsetLabel := widget.NewLabel("Time Offset (seconds):")
	swearApp.offsetEntry = widget.NewEntry()
	swearApp.offsetEntry.SetPlaceHolder("0.0 (negative = earlier, positive = later)")

	swearApp.wordLevelMute = widget.NewCheck("Mute only the swear word, not the whole subtitle line (uses speech recognition)", nil)
	swearApp.wordLevelMute.SetChecked(true)

	// Process button
	swearApp.processBtn = widget.NewButton("Generate FFmpeg Command", swearApp.processVideo)
	swearApp.processBtn.Disable()

	// Execute button
	swearApp.executeBtn = widget.NewButton("Execute FFmpeg", swearApp.executeFFmpeg)
	swearApp.executeBtn.Disable()

	// Settings button
	swearApp.settingsBtn = widget.NewButton("Settings", swearApp.showSettings)

	// Progress bars
	swearApp.progressBar = widget.NewProgressBarInfinite()
	swearApp.progressBar.Hide()

	swearApp.realProgressBar = widget.NewProgressBar()
	swearApp.realProgressBar.SetValue(0) // Initialize to 0%
	swearApp.realProgressBar.Hide()

	swearApp.progressLabel = widget.NewLabel("")
	swearApp.progressLabel.Hide()

	// Log text area
	swearApp.logText = widget.NewMultiLineEntry()
	swearApp.logText.SetPlaceHolder("Process log will appear here...")
	swearApp.logText.Wrapping = fyne.TextWrapWord // Enable word wrapping to prevent horizontal scroll
	logScroll := container.NewScroll(swearApp.logText)
	logScroll.SetMinSize(fyne.NewSize(400, 150))

	// Layout
	fileSection := container.NewVBox(
		swearApp.videoButton, swearApp.videoLabel,
		swearApp.folderButton,
		swearApp.srtButton, swearApp.srtLabel,
		swearApp.autoOutput,
		outputButton, swearApp.outputLabel,
	)

	offsetSection := container.NewVBox(
		offsetLabel,
		swearApp.offsetEntry,
		swearApp.wordLevelMute,
	)

	buttonSection := container.NewHBox(
		swearApp.processBtn,
		swearApp.executeBtn,
		swearApp.settingsBtn,
	)

	progressSection := container.NewVBox(
		swearApp.progressBar,
		swearApp.realProgressBar,
		swearApp.progressLabel,
	)

	controls := container.NewVBox(
		title,
		widget.NewSeparator(),
		fileSection,
		widget.NewSeparator(),
		offsetSection,
		widget.NewSeparator(),
		buttonSection,
		progressSection,
		widget.NewSeparator(),
		widget.NewLabel("Output Log:"),
	)

	// The log fills whatever space is left, so it grows/shrinks as the window
	// is resized from its edges or corners.
	content := container.NewBorder(controls, nil, nil, nil, logScroll)

	myWindow.SetContent(container.NewPadded(content))
	myWindow.ShowAndRun()
}
