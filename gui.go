package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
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
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	_ "modernc.org/sqlite"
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

// defaultSwears is the swear list until it's edited in Settings.
var defaultSwears = []string{"asshole", "cunt", "shit", "fuck", "fucker", "mother fucker", "bullshit", "fucking", "shithead", "cock", "jesus", "christ", "jesus christ", "goddammit", "goddamn", "god damn", "bitch", "dickhead"}

// commonSwears and commonBlasphemies are the word lists Settings can add to
// the swear list. Every plural and ending is listed because only whole words match.
var commonSwears = []string{
	"fuck", "fucks", "fucked", "fucker", "fuckers", "fucking", "fuckin", "fucked up", "fuckhead",
	"fuckface", "clusterfuck", "motherfucker", "motherfuckers", "motherfucking", "mother fucker",
	"shit", "shits", "shitty", "shitting", "shithead", "shithole", "shitload", "shitfaced",
	"bullshit", "horseshit", "dipshit", "asshole", "assholes", "jackass", "dumbass", "smartass",
	"badass", "bitch", "bitches", "bitching", "bitchy", "son of a bitch", "bastard", "bastards",
	"cunt", "cunts", "cock", "cocks", "cocksucker", "cocksuckers", "cocksucking", "dick", "dicks",
	"dickhead", "prick", "pricks", "pussy", "pussies", "twat", "slut", "whore", "tits", "douche",
	"douchebag", "piss", "pissed", "pissing", "crap", "crappy", "damn", "damned", "dammit", "damn it",
	"arse", "arsehole", "wanker", "bollocks", "bugger",
}

var commonBlasphemies = []string{
	"jesus", "christ", "jesus christ", "jeez", "geez", "goddamn",
	"goddamned", "goddammit", "god damn", "god dammit", "oh my god", "my god", "good god", "dear god",
	"by god", "swear to god", "god almighty", "for god's sake", "good lord", "oh lord",
	"lord almighty", "holy hell",
}

// subtitleChoice is one entry in the Subtitles menu: an .srt file, or a
// built-in text track that's extracted when cleaning starts.
type subtitleChoice struct {
	label   string
	srtPath string
	track   *SubtitleStream
	finder  *subdlFinder // set when the .srt was downloaded from SubDL this session
}

// SwearKillerApp holds the GUI state
type SwearKillerApp struct {
	videoPath       string
	outputPath      string
	subtitleChoices []subtitleChoice
	showRoot        string
	showTodo        []string
	swears          []string
	subdlAPIKey     string
	history         *historyDB
	isRunning       bool
	isListingSubs   bool // looking through the chosen video for subtitles
	isFetchingSubs  bool // downloading subtitles from SubDL
	subdlFinder     *subdlFinder
	myWindow        fyne.Window

	cleanTab          *fyne.Container
	modeChoice        *widget.RadioGroup
	cleanForm         *fyne.Container
	videoRows         []fyne.CanvasObject
	showRows          []fyne.CanvasObject
	videoName         *widget.Label
	videoFolder       *widget.RichText
	chooseVideoBtn    *widget.Button
	subtitleSelect    *widget.Select
	subtitleNote      *widget.RichText
	chooseSRTBtn      *widget.Button
	downloadSubsBtn   *widget.Button
	outputName        *widget.Label
	outputFolder      *widget.RichText
	changeOutputBtn   *widget.Button
	showName          *widget.Label
	showFolder        *widget.RichText
	chooseShowBtn     *widget.Button
	episodesText      *widget.Label
	episodesNote      *widget.RichText
	showSubtitlesText *widget.Label
	offsetEntry       *widget.Entry
	scenesEntry       *widget.Entry
	wordLevelMute     *widget.Check
	cleanBtn          *widget.Button
	statusIcon        *widget.Icon
	statusLabel       *widget.Label
	progressBar       *widget.ProgressBar
	activityBar       *widget.ProgressBarInfinite
	logText           *widget.Label
	logScroll         *container.Scroll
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

// swearCues returns the subtitle lines containing swears, shifted by offset
// seconds. Lines shifted to before the video starts are dropped.
func swearCues(cues []subtitleCue, swears []string, offset float64) []SwearCue {
	swearPatterns := compileSwearPatterns(swears)
	var found []SwearCue
	for _, cue := range cues {
		text := strings.ToLower(cue.Text)
		for _, pattern := range swearPatterns {
			if !pattern.MatchString(text) {
				continue
			}
			if end := cue.End + offset; end > 0 {
				found = append(found, SwearCue{Segment: Segment{Start: max(cue.Start+offset, 0), End: end}, Text: text})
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

// subdlSearch runs a SubDL search and returns the title it matched ("" when
// SubDL doesn't know it) with that title's English subtitles.
func subdlSearch(apiKey string, query url.Values) (matchedTitle string, matchedYear int, found []subdlSubtitle, err error) {
	query.Set("api_key", apiKey)
	query.Set("languages", "EN")
	query.Set("subs_per_page", "30")
	query.Set("releases", "1") // other release names each subtitle is known to fit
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
		return "", 0, nil, nil // SubDL doesn't know the title
	}
	for _, subtitle := range answer.Subtitles {
		if strings.EqualFold(subtitle.Language, "EN") {
			found = append(found, subtitle)
		}
	}
	return answer.Results[0].Name, int(answer.Results[0].Year), found, nil
}

// subdlSearchEpisode finds English subtitles for one episode, including
// season packs that contain it.
func subdlSearchEpisode(apiKey, show string, season, episode int) (matchedTitle string, matchedYear int, found []subdlSubtitle, err error) {
	matchedTitle, matchedYear, subtitles, err := subdlSearch(apiKey, url.Values{
		"film_name":      {show},
		"type":           {"tv"},
		"season_number":  {strconv.Itoa(season)},
		"episode_number": {strconv.Itoa(episode)},
		"unpack":         {"1"}, // list the files inside season packs
	})
	for _, subtitle := range subtitles {
		if subtitle.coversEpisode(season, episode) {
			found = append(found, subtitle)
		}
	}
	return matchedTitle, matchedYear, found, err
}

// subdlSearchMovie finds English subtitles for a film. year may be 0.
func subdlSearchMovie(apiKey, title string, year int) (matchedTitle string, matchedYear int, found []subdlSubtitle, err error) {
	query := url.Values{"film_name": {title}, "type": {"movie"}}
	if year != 0 {
		query.Set("year", strconv.Itoa(year))
	}
	return subdlSearch(apiKey, query)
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

var (
	movieYearPattern    = regexp.MustCompile(`\b(19[2-9]\d|20\d\d)\b`)
	movieReleasePattern = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|576p|480p|4k|uhd|blu-?ray|bdrip|brrip|remux|web-?dl|web-?rip|hdtv|dvdrip|hdrip|x26[45]|h\.?26[45]|hevc|extended|unrated|remastered|proper|repack|imax|directors?)\b`)
)

// movieFromFileName guesses a film's title and year from its file name
// ("Heat.1995.1080p.BluRay.mkv", "Blade Runner 2049 (2017).mkv"), using the
// folder's name instead when only that has the year ("Heat (1995)/Heat.mkv").
func movieFromFileName(videoPath string) (title string, year int) {
	parse := func(text string) (string, int) {
		text = regexp.MustCompile(`\[[^\]]*\]`).ReplaceAllString(text, " ")
		if location := movieReleasePattern.FindStringIndex(text); location != nil && location[0] > 0 {
			text = text[:location[0]]
		}
		found := 0
		// The last year is the film's, unless the name starts with it: "1917" is a title.
		if years := movieYearPattern.FindAllStringIndex(text, -1); len(years) > 0 && years[len(years)-1][0] > 0 {
			last := years[len(years)-1]
			found, _ = strconv.Atoi(text[last[0]:last[1]])
			text = text[:last[0]]
		}
		text = strings.Join(strings.FieldsFunc(text, func(r rune) bool { return r == '.' || r == '_' || r == ' ' }), " ")
		return strings.Trim(text, " -(["), found
	}
	title, year = parse(strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath)))
	if year == 0 {
		if folderTitle, folderYear := parse(filepath.Base(filepath.Dir(videoPath))); folderYear != 0 && folderTitle != "" {
			return folderTitle, folderYear
		}
	}
	return title, year
}

// sortByRelease puts the subtitles most likely timed like the video first.
func sortByRelease(videoPath string, subtitles []subdlSubtitle) {
	video := parseRelease(strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath)))
	score := func(s subdlSubtitle) int {
		return releaseScore(video, append([]string{s.ReleaseName}, s.Releases...))
	}
	sort.SliceStable(subtitles, func(i, j int) bool { return score(subtitles[i]) > score(subtitles[j]) })
}

// subdlFinder downloads SubDL subtitles for the one video chosen on the Clean
// tab. Each fetchNext downloads the next-best candidate, so it can be called
// again when the last one turned out to be wrong.
type subdlFinder struct {
	apiKey, videoPath string
	title             string // what SubDL matched, like "Heat (1995)" or "Breaking Bad S01E03"
	candidates        []subdlSubtitle
	isSearched        bool
	next              int
	saved             string // the .srt this finder wrote
}

// fetchNext downloads the next candidate and saves it next to the video,
// returning the saved path and the release the subtitles were made for.
func (f *subdlFinder) fetchNext(logf func(string)) (srtPath, release string, err error) {
	var season, episode int
	code := episodeCode(filepath.Base(f.videoPath))
	fmt.Sscanf(code, "S%02dE%02d", &season, &episode)
	if !f.isSearched {
		if code != "" {
			packs, singles, err := searchEpisodeSubtitles(f.apiKey, f.videoPath, season, episode, logf)
			if err != nil {
				return "", "", err
			}
			show, _ := showFromFileName(f.videoPath)
			f.title = show + " " + code
			f.candidates = append(singles, packs...)
		} else if f.title, f.candidates, err = searchMovieSubtitles(f.apiKey, f.videoPath, logf); err != nil {
			return "", "", err
		}
		sortByRelease(f.videoPath, f.candidates)
		f.isSearched = true
	}
	for f.next < len(f.candidates) {
		subtitle := f.candidates[f.next]
		logf("Downloading subtitles from SubDL: " + subtitle.ReleaseName)
		files, err := subdlDownload(f.apiKey, subtitle.URL)
		if err != nil {
			return "", "", err
		}
		f.next++
		knownEpisodes := map[string]int{}
		for _, file := range subtitle.UnpackFiles {
			knownEpisodes[filepath.Base(file.Name)] = int(file.Episode)
		}
		data := bestSubtitleFile(files, season, episode, knownEpisodes)
		if data == nil {
			continue
		}
		// A subtitle file already next to the video is the user's own, so the
		// download is saved beside it instead of replacing it.
		srtPath = sidecarPath(f.videoPath)
		if fileExists(srtPath) && srtPath != f.saved {
			srtPath = strings.TrimSuffix(srtPath, ".srt") + ".subdl.srt"
		}
		if err := os.WriteFile(srtPath, data, 0644); err != nil {
			return "", "", fmt.Errorf("saving subtitles: %v", err)
		}
		f.saved = srtPath
		return srtPath, subtitle.ReleaseName, nil
	}
	if len(f.candidates) == 0 {
		return "", "", fmt.Errorf("SubDL has no English subtitles for %s. Choose an .srt file instead", f.title)
	}
	return "", "", fmt.Errorf("SubDL has no more subtitles to try for %s. Choose an .srt file instead", f.title)
}

// searchMovieSubtitles looks a film up on SubDL by the title and year in its
// file name and returns what SubDL matched and its subtitles.
func searchMovieSubtitles(apiKey, videoPath string, logf func(string)) (matched string, found []subdlSubtitle, err error) {
	const howToName = "Rename the file to the film's exact title and year, like Heat (1995).mkv"
	title, year := movieFromFileName(videoPath)
	if title == "" {
		return "", nil, fmt.Errorf("couldn't tell the film's title from the file name. %s", howToName)
	}
	matchedTitle, matchedYear, found, err := subdlSearchMovie(apiKey, title, year)
	if err != nil {
		return "", nil, err
	}
	if matchedTitle == "" {
		return "", nil, fmt.Errorf("SubDL doesn't know a film called %q. %s", title, howToName)
	}
	matched = fmt.Sprintf("%s (%d)", matchedTitle, matchedYear)
	if !sameShowName(matchedTitle, title) || (year != 0 && matchedYear != 0 && (matchedYear < year-1 || matchedYear > year+1)) {
		return "", nil, fmt.Errorf("SubDL matched a different film: %s instead of %q (%d). %s", matched, title, year, howToName)
	}
	logf(fmt.Sprintf("SubDL: found %s with %d English subtitles", matched, len(found)))
	return matched, found, nil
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
		packs, singles, err := searchEpisodeSubtitles(f.apiKey, videoPath, season, episode, logf)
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

// searchEpisodeSubtitles looks the episode up on SubDL and returns its season
// packs and single-episode subtitles, each ordered by how likely they match
// the video.
func searchEpisodeSubtitles(apiKey, videoPath string, season, episode int, logf func(string)) (packs, singles []subdlSubtitle, err error) {
	show, year := showFromFileName(videoPath)
	if show == "" {
		return nil, nil, fmt.Errorf("couldn't tell the show's name from the file name or folders")
	}
	title, titleYear, found, err := subdlSearchEpisode(apiKey, show, season, episode)
	if err != nil {
		return nil, nil, err
	}
	if title == "" {
		return nil, nil, fmt.Errorf("SubDL doesn't know a show called %q. Rename the folder or files to the show's exact title", show)
	}
	if !sameShowName(title, show) || (year != 0 && titleYear != 0 && (titleYear < year-1 || titleYear > year+1)) {
		return nil, nil, fmt.Errorf("SubDL matched a different show: %q (%d) instead of %q (%d)", title, titleYear, show, year)
	}

	for _, subtitle := range found {
		if subtitle.isPack() {
			packs = append(packs, subtitle)
		} else {
			singles = append(singles, subtitle)
		}
	}
	sortByRelease(videoPath, packs)
	sortByRelease(videoPath, singles)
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

// bestSubtitleFile picks the file for an episode (0 for a film) out of a
// download, skipping "forced" files that only cover foreign-language lines.
// knownEpisodes maps file names to episodes from SubDL's index of the pack
// (may be nil).
func bestSubtitleFile(files map[string][]byte, season, episode int, knownEpisodes map[string]int) []byte {
	var best []byte
	var bestName string
	for name, data := range files {
		lower := strings.ToLower(name)
		if strings.Contains(lower, "forced") {
			continue
		}
		if episode > 0 && len(files) > 1 && subtitleFileEpisode(name, season, knownEpisodes) != episode {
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
	app.runChooser(fmt.Sprintf(`on run argv
	activate
	return POSIX path of (%s with prompt (item 1 of argv))
end run`, chooser), []string{prompt}, onPicked)
}

// cleanOutputPath returns where a video's clean copy goes: the same folder,
// with "-CLEAN" added to the name and an .mp4 extension.
func cleanOutputPath(videoPath string) string {
	return strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + "-CLEAN.mp4"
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

// cleanEpisode finds the swears in one episode and writes its clean copy to
// outputPath.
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
	if !strings.HasPrefix(source, "built-in") {
		var fetchNext func() (string, error)
		if fetcher != nil && fetcher.wrote(srtPath) {
			fetchNext = func() (string, error) { return fetcher.fetch(videoPath, logf) }
		}
		if allCues, err = alignSubtitles(videoPath, srtPath, allCues, offset, fetchNext, logf); err != nil {
			return err
		}
	}

	cues := swearCues(allCues, swears, 0)
	logf(fmt.Sprintf("Found %d subtitle lines with swears", len(cues)))
	return muteSwears(videoPath, outputPath, cues, swears, isWordLevel, logf, onProgress)
}

// alignSubtitles checks subtitles that didn't come from the video itself
// against its audio and returns them with small timing differences fixed.
// cues already have offset applied. When they don't line up, fetchNext (may
// be nil) downloads replacement subtitles to try and returns their path.
func alignSubtitles(videoPath, srtPath string, cues []subtitleCue, offset float64, fetchNext func() (string, error),
	logf func(string)) ([]subtitleCue, error) {
	if problem := whisperSetupProblem(); problem != "" {
		logf(fmt.Sprintf("⚠️ Can't check that the subtitles match the audio (%s)", problem))
		return cues, nil
	}
	for {
		fix, matched, heard, isMatch, err := measureSubtitleOffset(videoPath, cues)
		if err != nil {
			logf(fmt.Sprintf("⚠️ Couldn't check that the subtitles match the audio: %v", err))
			return cues, nil
		}
		if isMatch && fix == 0 {
			logf(fmt.Sprintf("Subtitles match the audio (%d of %d clearly heard lines)", matched, heard))
			return cues, nil
		}
		if isMatch {
			logf(fmt.Sprintf("Subtitles were %.1fs %s; corrected (%d of %d clearly heard lines matched)", math.Abs(fix), map[bool]string{true: "early", false: "late"}[fix > 0], matched, heard))
			return shiftCues(cues, fix), nil
		}
		if fetchNext == nil {
			return nil, fmt.Errorf("the subtitles (%s) don't match this video's audio: only %d of %d clearly heard lines lined up. "+
				"They're probably for a different release, cut, or frame rate. Replace the .srt with one made for this release", filepath.Base(srtPath), matched, heard)
		}
		logf(fmt.Sprintf("❌ These subtitles don't match the audio (%d of %d clearly heard lines lined up); trying another", matched, heard))
		if srtPath, err = fetchNext(); err != nil {
			return nil, err
		}
		if cues, err = parseSRTFile(srtPath); err != nil {
			return nil, err
		}
		cues = shiftCues(cues, offset)
	}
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

// historySchema records every cleaning run (a folder, or one video) and each
// video's result and log, so problems can be looked into later.
//
//	runs.outcome:  running, finished, stopped, interrupted
//	videos.status: cleaning, cleaned, failed, interrupted
const historySchema = `
CREATE TABLE IF NOT EXISTS runs (
	id          INTEGER PRIMARY KEY,
	path        TEXT NOT NULL,
	started_at  TEXT NOT NULL,
	finished_at TEXT,
	outcome     TEXT NOT NULL DEFAULT 'running',
	summary     TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS videos (
	id          INTEGER PRIMARY KEY,
	run_id      INTEGER NOT NULL REFERENCES runs(id),
	video_path  TEXT NOT NULL,
	output_path TEXT NOT NULL,
	started_at  TEXT NOT NULL,
	finished_at TEXT,
	status      TEXT NOT NULL DEFAULT 'cleaning',
	error       TEXT NOT NULL DEFAULT '',
	log         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS videos_by_run ON videos(run_id);`

// historyDB is the cleaning history. Its write methods do nothing on a nil
// *historyDB, which is how the app runs when the database couldn't be opened.
type historyDB struct {
	db      *sql.DB
	onError func(error) // reports a failed save; cleaning carries on regardless
}

// historyPath is ~/Library/Application Support/swear-killer/history.db on macOS.
func historyPath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "swear-killer", "history.db"), nil
}

// openHistory opens the history database at path, creating it if needed.
// Anything still marked in progress was cut off when the app last quit.
func openHistory(path string, onError func(error)) (*historyDB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	// One connection, so a folder run's saves and the History window's reads
	// take turns instead of failing with "database is locked".
	db.SetMaxOpenConns(1)
	now := historyNow()
	_, err = db.Exec(historySchema)
	if err == nil {
		_, err = db.Exec(`UPDATE videos SET status = 'interrupted', finished_at = ? WHERE status = 'cleaning'`, now)
	}
	if err == nil {
		_, err = db.Exec(`UPDATE runs SET outcome = 'interrupted', finished_at = ? WHERE outcome = 'running'`, now)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &historyDB{db: db, onError: onError}, nil
}

func historyNow() string { return time.Now().Format(time.RFC3339) }

// save runs a write and returns the new row's ID for inserts.
func (h *historyDB) save(query string, args ...any) int64 {
	if h == nil {
		return 0
	}
	result, err := h.db.Exec(query, args...)
	if err != nil {
		h.onError(err)
		return 0
	}
	id, _ := result.LastInsertId()
	return id
}

func (h *historyDB) startRun(path string) int64 {
	return h.save(`INSERT INTO runs (path, started_at) VALUES (?, ?)`, path, historyNow())
}

func (h *historyDB) finishRun(runID int64, outcome, summary string) {
	h.save(`UPDATE runs SET outcome = ?, summary = ?, finished_at = ? WHERE id = ?`, outcome, summary, historyNow(), runID)
}

func (h *historyDB) startVideo(runID int64, videoPath, outputPath string) int64 {
	return h.save(`INSERT INTO videos (run_id, video_path, output_path, started_at) VALUES (?, ?, ?, ?)`,
		runID, videoPath, outputPath, historyNow())
}

func (h *historyDB) finishVideo(videoID int64, status, errorText, log string) {
	h.save(`UPDATE videos SET status = ?, error = ?, log = ?, finished_at = ? WHERE id = ?`,
		status, errorText, log, historyNow(), videoID)
}

type runRecord struct {
	ID               int64
	Path             string
	StartedAt        string
	Outcome, Summary string
	Cleaned, Failed  int
}

// recentRuns lists runs newest first; onlyProblems keeps just the runs with a
// failed or interrupted video.
func (h *historyDB) recentRuns(onlyProblems bool) ([]runRecord, error) {
	rows, err := h.db.Query(`
		SELECT r.id, r.path, r.started_at, r.outcome, r.summary,
			COUNT(v.id) FILTER (WHERE v.status = 'cleaned'),
			COUNT(v.id) FILTER (WHERE v.status IN ('failed', 'interrupted')) AS failed
		FROM runs r LEFT JOIN videos v ON v.run_id = r.id
		GROUP BY r.id
		HAVING NOT ? OR failed > 0
		ORDER BY r.id DESC
		LIMIT 500`, onlyProblems)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []runRecord
	for rows.Next() {
		var run runRecord
		if err := rows.Scan(&run.ID, &run.Path, &run.StartedAt, &run.Outcome, &run.Summary, &run.Cleaned, &run.Failed); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

type videoRecord struct {
	VideoPath, OutputPath string
	StartedAt, FinishedAt string
	Status, Error, Log    string
}

// runVideos lists a run's videos in the order they were cleaned.
func (h *historyDB) runVideos(runID int64, onlyProblems bool) ([]videoRecord, error) {
	rows, err := h.db.Query(`
		SELECT video_path, output_path, started_at, IFNULL(finished_at, ''), status, error, log
		FROM videos
		WHERE run_id = ? AND (NOT ? OR status IN ('failed', 'interrupted'))
		ORDER BY id`, runID, onlyProblems)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var videos []videoRecord
	for rows.Next() {
		var video videoRecord
		if err := rows.Scan(&video.VideoPath, &video.OutputPath, &video.StartedAt, &video.FinishedAt,
			&video.Status, &video.Error, &video.Log); err != nil {
			return nil, err
		}
		videos = append(videos, video)
	}
	return videos, rows.Err()
}

var (
	videoStatusText = map[string]string{
		"cleaning":    "Being cleaned now",
		"cleaned":     "Cleaned",
		"failed":      "Failed",
		"interrupted": "Interrupted: the app was closed while this was being cleaned",
	}
	runOutcomeText = map[string]string{"running": "in progress", "stopped": "stopped after a failure", "interrupted": "app was closed mid-run"}
)

func formatHistoryTime(stamp string) string {
	parsed, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return stamp
	}
	return parsed.Local().Format("Mon Jan 2 2006, 3:04 PM")
}

// historyTook returns how long from start to finish, or "" if unfinished.
func historyTook(started, finished string) string {
	start, err := time.Parse(time.RFC3339, started)
	if err != nil {
		return ""
	}
	end, err := time.Parse(time.RFC3339, finished)
	if err != nil {
		return ""
	}
	return end.Sub(start).String()
}

func describeRun(run runRecord) string {
	parts := []string{formatHistoryTime(run.StartedAt), fmt.Sprintf("%d cleaned", run.Cleaned)}
	if run.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", run.Failed))
	}
	if note := runOutcomeText[run.Outcome]; note != "" {
		parts = append(parts, note)
	}
	return strings.Join(parts, " · ")
}

func describeVideo(video videoRecord) string {
	var text strings.Builder
	fmt.Fprintf(&text, "Started %s", formatHistoryTime(video.StartedAt))
	if took := historyTook(video.StartedAt, video.FinishedAt); took != "" {
		fmt.Fprintf(&text, " (took %s)", took)
	}
	fmt.Fprintf(&text, "\nVideo: %s", video.VideoPath)
	if video.Status == "cleaned" {
		fmt.Fprintf(&text, "\nClean copy: %s", video.OutputPath)
	}
	if video.Error != "" {
		fmt.Fprintf(&text, "\n\nWhat went wrong:\n%s", video.Error)
	}
	if video.Log != "" {
		fmt.Fprintf(&text, "\n\nLog:\n%s", strings.TrimSpace(video.Log))
	}
	return text.String()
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

func main() {
	// Apps opened from Finder or the Dock don't get the shell's PATH, so add
	// the Homebrew folders where ffmpeg, ffprobe and whisper-cli are installed.
	os.Setenv("PATH", strings.Join([]string{os.Getenv("PATH"), "/opt/homebrew/bin", "/usr/local/bin"}, string(os.PathListSeparator)))
	myApp := app.NewWithID("com.swear-killer.app")
	myApp.Settings().SetTheme(appTheme{theme.DefaultTheme()})
	buildMainWindow(myApp).ShowAndRun()
}

// appTheme is Fyne's default theme with a darker light-mode secondary text
// color, so hints stay readable (4.5:1) on the white background.
type appTheme struct{ fyne.Theme }

func (t appTheme) Color(name fyne.ThemeColorName, variant fyne.ThemeVariant) color.Color {
	if name == theme.ColorNamePlaceHolder && variant == theme.VariantLight {
		return color.NRGBA{R: 0x6b, G: 0x6b, B: 0x6b, A: 0xff}
	}
	return t.Theme.Color(name, variant)
}

// secondaryText is smaller, dimmer text for hints and supporting details.
func secondaryText(text string) *widget.RichText {
	rich := widget.NewRichText(&widget.TextSegment{Text: text, Style: widget.RichTextStyle{
		ColorName: theme.ColorNamePlaceHolder,
		SizeName:  theme.SizeNameCaptionText,
	}})
	rich.Wrapping = fyne.TextWrapWord
	return rich
}

func setSecondaryText(rich *widget.RichText, text string) {
	rich.Segments[0].(*widget.TextSegment).Text = text
	rich.Refresh()
	rich.Show()
}

// tightStack stacks a value over its secondary details. The negative padding
// pulls the lines together past the text widgets' built-in inner padding.
func tightStack(objects ...fyne.CanvasObject) *fyne.Container {
	return container.New(layout.NewCustomPaddedVBoxLayout(-theme.InnerPadding()*0.75), objects...)
}

func formLabel(text string) *widget.Label {
	return widget.NewLabelWithStyle(text, fyne.TextAlignTrailing, fyne.TextStyle{Bold: true})
}

// tildePath shortens a path in the home folder to start with "~".
func tildePath(path string) string {
	home, err := os.UserHomeDir()
	if err == nil && strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
}

// formatTimeLeft turns seconds into "3 min left" or "40s left".
func formatTimeLeft(seconds float64) string {
	if seconds >= 60 {
		return fmt.Sprintf("%.0f min left", math.Ceil(seconds/60))
	}
	return fmt.Sprintf("%.0fs left", seconds)
}

const (
	modeVideo = "One video"
	modeShow  = "A whole show"
)

// buildMainWindow creates the app's main window: Clean, History and Settings tabs.
func buildMainWindow(myApp fyne.App) fyne.Window {
	myWindow := myApp.NewWindow("Swear Killer")
	myWindow.Resize(fyne.NewSize(780, 760))

	app := &SwearKillerApp{
		swears:   append([]string(nil), defaultSwears...),
		myWindow: myWindow,
	}
	app.loadSettings()

	cleanTab := app.buildCleanTab()
	path, err := historyPath()
	if err == nil {
		app.history, err = openHistory(path, func(err error) {
			fyne.Do(func() { app.log("⚠️ Couldn't save this to the cleaning history: " + err.Error()) })
		})
	}
	if err != nil {
		app.log(fmt.Sprintf("⚠️ The cleaning history couldn't be opened, so nothing will be recorded this session: %v", err))
	}
	historyTab, reloadHistory := app.buildHistoryTab()

	tabs := container.NewAppTabs(
		container.NewTabItem("Clean", cleanTab),
		container.NewTabItem("History", historyTab),
		container.NewTabItem("Settings", app.buildSettingsTab()),
	)
	tabs.OnSelected = func(tab *container.TabItem) {
		if tab.Text == "History" {
			reloadHistory()
		}
	}
	myWindow.SetContent(tabs)
	if problem := missingToolsProblem(); problem != "" {
		app.log(problem)
		dialog.ShowInformation("Setup needed", problem, myWindow)
	}
	return myWindow
}

// missingToolsProblem says which of the tools every clean needs aren't
// installed and how to install them, or "" if they're all found.
func missingToolsProblem() string {
	var missing []string
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("Swear Killer can't clean videos yet because it couldn't find %s.\n"+
		"Install it with Homebrew (https://brew.sh) by running this in Terminal,\n"+
		"then reopen Swear Killer:\n\n  brew install ffmpeg", strings.Join(missing, " and "))
}

// buildCleanTab lays out choosing what to clean, the options, the Clean
// button, progress, and the activity log.
func (app *SwearKillerApp) buildCleanTab() fyne.CanvasObject {
	app.videoName = widget.NewLabel("")
	app.videoName.Truncation = fyne.TextTruncateEllipsis
	app.videoName.Hide()
	app.videoFolder = secondaryText("Choose a movie or episode to clean.")
	app.chooseVideoBtn = widget.NewButton("Choose…", func() {
		app.pickPath("Choose a video to clean", false, app.chooseVideo)
	})

	app.subtitleSelect = widget.NewSelect(nil, func(string) { app.updateControls() })
	app.subtitleSelect.PlaceHolder = "Choose a video first"
	app.subtitleNote = secondaryText("")
	app.subtitleNote.Hide()
	app.chooseSRTBtn = widget.NewButton("Choose .srt…", func() {
		app.pickPath("Choose the subtitles (.srt) for this video", false, app.chooseSRT)
	})
	app.downloadSubsBtn = widget.NewButton("Download from SubDL", app.downloadSubtitles)

	app.outputName = widget.NewLabel("")
	app.outputName.Truncation = fyne.TextTruncateEllipsis
	app.outputName.Hide()
	app.outputFolder = secondaryText(`Next to the video, with "-CLEAN" added to the name.`)
	app.changeOutputBtn = widget.NewButton("Change…", app.chooseOutput)

	app.showName = widget.NewLabel("")
	app.showName.Truncation = fyne.TextTruncateEllipsis
	app.showName.Hide()
	app.showFolder = secondaryText("Choose the show's folder. Season folders inside it are included.")
	app.chooseShowBtn = widget.NewButton("Choose…", func() {
		app.pickPath("Choose a show's folder (its season folders are included)", true, app.chooseShow)
	})
	app.episodesText = widget.NewLabel("")
	app.episodesText.Wrapping = fyne.TextWrapWord
	app.episodesText.Hide()
	app.episodesNote = secondaryText("Episodes are found by the code in their names, like S01E01.")
	app.showSubtitlesText = widget.NewLabel("")
	app.showSubtitlesText.Wrapping = fyne.TextWrapWord
	app.updateShowSubtitlesText()
	showOutput := widget.NewLabel(`Next to each episode, with "-CLEAN" added to the name.`)
	showOutput.Wrapping = fyne.TextWrapWord

	app.offsetEntry = widget.NewEntry()
	app.offsetEntry.SetPlaceHolder("0")
	app.offsetEntry.Validator = func(text string) error {
		if _, err := parseOffset(text); err != nil {
			return errors.New("enter seconds, like -1.5")
		}
		return nil
	}
	app.offsetEntry.OnChanged = func(string) { app.updateControls() }
	offsetField := container.NewGridWrap(fyne.NewSize(110, app.offsetEntry.MinSize().Height), app.offsetEntry)
	timing := tightStack(container.NewHBox(offsetField, widget.NewLabel("seconds")),
		secondaryText("Shifts the subtitles: negative is earlier, positive is later. Usually 0."))

	app.wordLevelMute = widget.NewCheck("Only the swear word, not the whole subtitle line", nil)
	mutingHint := "Speech recognition finds exactly when each swear is said."
	if problem := whisperSetupProblem(); problem != "" {
		mutingHint = fmt.Sprintf("Unavailable because %s, so whole lines are muted. Setup steps are in the log below.", problem)
		app.log(whisperSetupSteps(problem))
	} else {
		app.wordLevelMute.SetChecked(true)
	}
	muting := tightStack(app.wordLevelMute, secondaryText(mutingHint))

	app.scenesEntry = widget.NewMultiLineEntry()
	app.scenesEntry.SetPlaceHolder("22:02-22:14\n44:01-45:59")
	app.scenesEntry.SetMinRowsVisible(3)
	scenesHint := secondaryText(skipScenesHint)
	app.scenesEntry.OnChanged = func(text string) {
		if _, err := parseSkipScenes(text); err != nil {
			setSecondaryText(scenesHint, err.Error())
		} else {
			setSecondaryText(scenesHint, skipScenesHint)
		}
		app.updateControls()
	}
	scenes := tightStack(app.scenesEntry, scenesHint)

	chooseRow := func(button *widget.Button, value ...fyne.CanvasObject) fyne.CanvasObject {
		return container.NewBorder(nil, nil, nil, container.NewVBox(button), tightStack(value...))
	}
	app.modeChoice = widget.NewRadioGroup([]string{modeVideo, modeShow}, func(string) { app.showMode() })
	app.modeChoice.Horizontal = true
	app.modeChoice.Required = true
	sharedRows := []fyne.CanvasObject{formLabel("Timing"), timing, formLabel("Muting"), muting}
	app.videoRows = append([]fyne.CanvasObject{
		formLabel("Clean"), container.NewHBox(app.modeChoice),
		formLabel("Video"), chooseRow(app.chooseVideoBtn, app.videoName, app.videoFolder),
		formLabel("Subtitles"), container.NewBorder(nil, nil, nil,
			container.NewVBox(container.NewHBox(app.downloadSubsBtn, app.chooseSRTBtn)),
			tightStack(app.subtitleSelect, app.subtitleNote)),
		formLabel("Save as"), chooseRow(app.changeOutputBtn, app.outputName, app.outputFolder),
	}, sharedRows...)
	app.videoRows = append(app.videoRows, formLabel("Skip scenes"), scenes)
	app.showRows = append([]fyne.CanvasObject{
		formLabel("Clean"), container.NewHBox(app.modeChoice),
		formLabel("Show"), chooseRow(app.chooseShowBtn, app.showName, app.showFolder),
		formLabel("Episodes"), tightStack(app.episodesText, app.episodesNote),
		formLabel("Subtitles"), app.showSubtitlesText,
		formLabel("Save as"), showOutput,
	}, sharedRows...)
	app.cleanForm = container.New(layout.NewFormLayout())

	app.cleanBtn = widget.NewButton("Clean Video", app.startCleaning)
	app.cleanBtn.Importance = widget.HighImportance
	app.statusIcon = widget.NewIcon(nil)
	app.statusIcon.Hide()
	app.statusLabel = widget.NewLabel("")
	app.statusLabel.Truncation = fyne.TextTruncateEllipsis // wrapping lines would grow into the progress bar
	app.statusLabel.Hide()
	app.progressBar = widget.NewProgressBar()
	app.progressBar.Hide()
	app.activityBar = widget.NewProgressBarInfinite()
	app.activityBar.Hide()
	app.activityBar.Stop()

	if app.logText == nil {
		app.logText = widget.NewLabel("")
	}
	app.logText.Wrapping = fyne.TextWrapWord
	app.logText.Selectable = true
	app.logScroll = container.NewVScroll(app.logText)
	logBackground := canvas.NewRectangle(theme.Color(theme.ColorNameInputBackground))
	logBackground.CornerRadius = theme.InputRadiusSize()
	fyne.CurrentApp().Settings().AddListener(func(fyne.Settings) {
		logBackground.FillColor = theme.Color(theme.ColorNameInputBackground)
		logBackground.Refresh()
	})

	top := container.NewVBox(
		app.cleanForm,
		container.NewHBox(layout.NewSpacer(), app.cleanBtn),
		container.NewVBox(container.NewBorder(nil, nil, app.statusIcon, nil, app.statusLabel), app.progressBar, app.activityBar),
		widget.NewLabelWithStyle("Activity", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
	)
	app.cleanTab = container.NewPadded(container.NewBorder(top, nil, nil, nil, container.NewStack(logBackground, app.logScroll)))
	app.modeChoice.SetSelected(modeVideo)
	return app.cleanTab
}

// showMode switches the form between cleaning one video and a whole show.
func (app *SwearKillerApp) showMode() {
	if app.isShowMode() {
		app.cleanForm.Objects = app.showRows
	} else {
		app.cleanForm.Objects = app.videoRows
	}
	app.updateControls()
}

func (app *SwearKillerApp) isShowMode() bool { return app.modeChoice.Selected == modeShow }

func whisperSetupSteps(problem string) string {
	modelPath := whisperModelPath()
	return fmt.Sprintf("Muting only the swear word is unavailable because %s. To turn it on, run these in Terminal, then reopen Swear Killer:\n"+
		"  brew install whisper-cpp\n  mkdir -p %q && curl -L -o %q %s",
		problem, filepath.Dir(modelPath), modelPath, whisperModelURL)
}

const skipScenesHint = "Optional. One start-end time per line. They're saved in an .edl file next to the clean copy, which Jellyfin uses to skip those scenes."

// parseSkipScenes reads one "start-end" time range per line, such as
// "22:02-22:14" or "1:02:03 - 1:04:10.5".
func parseSkipScenes(text string) ([]Segment, error) {
	var scenes []Segment
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		problem := fmt.Errorf("%q isn't a time range like 22:02-22:14", line)
		startText, endText, isRange := strings.Cut(strings.ReplaceAll(line, "–", "-"), "-")
		if !isRange {
			return nil, problem
		}
		start, startErr := parseClockTime(startText)
		end, endErr := parseClockTime(endText)
		if startErr != nil || endErr != nil {
			return nil, problem
		}
		if end <= start {
			return nil, fmt.Errorf("%q ends before it starts", line)
		}
		scenes = append(scenes, Segment{Start: start, End: end})
	}
	return scenes, nil
}

// parseClockTime turns "45", "22:02" or "1:02:03.5" into seconds.
func parseClockTime(text string) (float64, error) {
	parts := strings.Split(strings.TrimSpace(text), ":")
	if len(parts) > 3 {
		return 0, errors.New("too many colons")
	}
	seconds := 0.0
	for i, part := range parts {
		value, err := strconv.ParseFloat(part, 64)
		if err != nil || value < 0 || (i > 0 && value >= 60) {
			return 0, errors.New("not a time")
		}
		seconds = seconds*60 + value
	}
	return seconds, nil
}

// writeSkipFile saves the scenes to skip as an .edl file named after the
// video. Each line is "start end 3" in seconds; 3 marks a commercial break,
// which Jellyfin (with an EDL plugin) and Kodi skip during playback.
func writeSkipFile(videoPath string, scenes []Segment) (string, error) {
	var lines strings.Builder
	for _, scene := range scenes {
		fmt.Fprintf(&lines, "%.3f %.3f 3\n", scene.Start, scene.End)
	}
	edlPath := strings.TrimSuffix(videoPath, filepath.Ext(videoPath)) + ".edl"
	return edlPath, os.WriteFile(edlPath, []byte(lines.String()), 0644)
}

func parseOffset(text string) (float64, error) {
	if text = strings.TrimSpace(text); text == "" {
		return 0, nil
	}
	return strconv.ParseFloat(text, 64)
}

// updateControls enables each control only when it can be used right now,
// and re-lays out the Clean tab for rows whose content changed.
func (app *SwearKillerApp) updateControls() {
	defer app.cleanTab.Refresh() // Fyne doesn't re-lay out a container when its contents grow, shrink, or appear
	setEnabled := func(control fyne.Disableable, isEnabled bool) {
		if isEnabled {
			control.Enable()
		} else {
			control.Disable()
		}
	}
	isIdle := !app.isRunning && !app.isFetchingSubs
	_, offsetErr := parseOffset(app.offsetEntry.Text)
	_, scenesErr := parseSkipScenes(app.scenesEntry.Text)
	setEnabled(app.scenesEntry, isIdle)
	setEnabled(app.modeChoice, isIdle)
	setEnabled(app.chooseVideoBtn, isIdle)
	setEnabled(app.chooseSRTBtn, isIdle && app.videoPath != "")
	setEnabled(app.downloadSubsBtn, isIdle && app.videoPath != "" && !app.isListingSubs)
	setEnabled(app.subtitleSelect, isIdle && len(app.subtitleSelect.Options) > 0)
	setEnabled(app.changeOutputBtn, isIdle && app.videoPath != "")
	setEnabled(app.chooseShowBtn, isIdle)
	setEnabled(app.offsetEntry, isIdle)
	setEnabled(app.wordLevelMute, isIdle && whisperSetupProblem() == "")

	if app.isShowMode() {
		switch len(app.showTodo) {
		case 0:
			app.cleanBtn.SetText("Clean Episodes")
		case 1:
			app.cleanBtn.SetText("Clean 1 Episode")
		default:
			app.cleanBtn.SetText(fmt.Sprintf("Clean %d Episodes", len(app.showTodo)))
		}
		setEnabled(app.cleanBtn, isIdle && offsetErr == nil && len(app.showTodo) > 0)
		return
	}
	app.cleanBtn.SetText("Clean Video")
	setEnabled(app.cleanBtn, isIdle && offsetErr == nil && scenesErr == nil && app.videoPath != "" && app.subtitleSelect.SelectedIndex() >= 0)
}

// log adds a line to the activity log and scrolls to it.
func (app *SwearKillerApp) log(message string) {
	if app.logText == nil {
		app.logText = widget.NewLabel("")
	}
	if app.logText.Text != "" {
		message = app.logText.Text + "\n" + message
	}
	app.logText.SetText(message)
	if app.logScroll != nil {
		app.logScroll.ScrollToBottom()
	}
}

func (app *SwearKillerApp) clearLog() {
	app.logText.SetText("")
}

// showStatus describes the work in progress above the log. A negative
// fraction shows a busy bar for steps whose progress can't be measured.
func (app *SwearKillerApp) showStatus(text string, fraction float64) {
	app.statusIcon.Hide()
	app.statusLabel.SetText(text)
	app.statusLabel.Show()
	if fraction < 0 {
		app.progressBar.Hide()
		app.activityBar.Show()
		app.activityBar.Start()
		app.cleanTab.Refresh()
		return
	}
	app.activityBar.Stop()
	app.activityBar.Hide()
	app.progressBar.SetValue(fraction)
	app.progressBar.Show()
	app.cleanTab.Refresh()
}

// showResult replaces the progress bars with how the run ended.
func (app *SwearKillerApp) showResult(text string, icon fyne.Resource) {
	app.activityBar.Stop()
	app.activityBar.Hide()
	app.progressBar.Hide()
	app.statusIcon.SetResource(icon)
	app.statusIcon.Show()
	app.statusLabel.SetText(text)
	app.statusLabel.Show()
	app.cleanTab.Refresh()
}

// setRunning locks the controls while cleaning.
func (app *SwearKillerApp) setRunning(isRunning bool) {
	app.isRunning = isRunning
	app.updateControls()
}

// chooseVideo shows the picked video and finds the subtitles it can use.
func (app *SwearKillerApp) chooseVideo(videoPath string) {
	app.videoPath = videoPath
	app.videoName.SetText(filepath.Base(videoPath))
	app.videoName.Show()
	setSecondaryText(app.videoFolder, tildePath(filepath.Dir(videoPath)))
	app.setOutputPath(cleanOutputPath(videoPath))

	app.subdlFinder = nil
	app.isListingSubs = true
	app.subtitleChoices = nil
	app.subtitleSelect.ClearSelected()
	app.subtitleSelect.SetOptions(nil)
	app.subtitleSelect.PlaceHolder = "Looking for subtitles…"
	app.subtitleSelect.Refresh()
	app.subtitleNote.Hide()
	app.updateControls()

	go func() {
		choices, best, note := findSubtitleChoices(videoPath)
		fyne.Do(func() {
			if app.videoPath != videoPath {
				return // another video was picked meanwhile
			}
			app.isListingSubs = false
			app.setSubtitleChoices(choices, best, note)
		})
	}()
}

// findSubtitleChoices lists an .srt next to the video and its built-in text
// subtitle tracks, and which to use by default (-1 for none). note explains
// when there are none.
func findSubtitleChoices(videoPath string) (choices []subtitleChoice, best int, note string) {
	best = -1
	if sidecar := findSidecarSRT(videoPath); sidecar != "" {
		choices = append(choices, subtitleChoice{label: filepath.Base(sidecar) + " (next to the video)", srtPath: sidecar})
		best = 0
	}
	streams, err := detectEmbeddedSubtitles(videoPath)
	if err != nil {
		return choices, best, fmt.Sprintf("Couldn't read the video's built-in subtitles (%v).", err)
	}
	preferred, hasPreferred := pickTextSubtitleTrack(streams)
	hasImageTracks := false
	for i := range streams {
		if !textSubtitleCodecs[streams[i].Codec] {
			hasImageTracks = true
			continue
		}
		if best < 0 && hasPreferred && streams[i].Index == preferred.Index {
			best = len(choices)
		}
		choices = append(choices, subtitleChoice{label: "Built-in: " + streams[i].Title, track: &streams[i]})
	}
	switch {
	case len(choices) > 0:
	case hasImageTracks:
		note = "The built-in subtitles are images, which can't be read as text. Download text ones from SubDL or choose an .srt file."
	default:
		note = "No subtitles found next to the video or built into it. Download them from SubDL or choose an .srt file."
	}
	return choices, best, note
}

func (app *SwearKillerApp) setSubtitleChoices(choices []subtitleChoice, best int, note string) {
	app.subtitleChoices = choices
	labels := make([]string, len(choices))
	for i, choice := range choices {
		labels[i] = choice.label
	}
	app.subtitleSelect.SetOptions(labels)
	app.subtitleSelect.PlaceHolder = "Choose subtitles"
	if len(choices) == 0 {
		app.subtitleSelect.PlaceHolder = "None found"
	}
	if best >= 0 {
		app.subtitleSelect.SetSelectedIndex(best)
	} else {
		app.subtitleSelect.ClearSelected()
	}
	app.subtitleSelect.Refresh()
	if note != "" {
		setSecondaryText(app.subtitleNote, note)
	} else {
		app.subtitleNote.Hide()
	}
	app.updateControls()
}

// chooseSRT adds a picked .srt to the Subtitles menu and selects it.
func (app *SwearKillerApp) chooseSRT(srtPath string) {
	for i, choice := range app.subtitleChoices {
		if choice.srtPath == srtPath {
			app.subtitleSelect.SetSelectedIndex(i)
			return
		}
	}
	choices := append([]subtitleChoice{{label: filepath.Base(srtPath), srtPath: srtPath}}, app.subtitleChoices...)
	app.setSubtitleChoices(choices, 0, "")
}

// downloadSubtitles fetches the chosen video's subtitles from SubDL, saves
// them next to it, and selects them. Each press fetches the next-best match.
func (app *SwearKillerApp) downloadSubtitles() {
	if app.subdlAPIKey == "" {
		setSecondaryText(app.subtitleNote, "Add your SubDL API key in Settings to download subtitles. It's free at subdl.com.")
		app.updateControls()
		return
	}
	if app.subdlFinder == nil || app.subdlFinder.apiKey != app.subdlAPIKey {
		app.subdlFinder = &subdlFinder{apiKey: app.subdlAPIKey, videoPath: app.videoPath}
	}
	finder := app.subdlFinder
	app.isFetchingSubs = true
	setSecondaryText(app.subtitleNote, "Looking on SubDL…")
	app.updateControls()

	go func() {
		srtPath, release, err := finder.fetchNext(func(message string) { fyne.Do(func() { app.log(message) }) })
		fyne.Do(func() {
			app.isFetchingSubs = false
			if err != nil {
				app.log(fmt.Sprintf("❌ No subtitles downloaded: %v", err))
				setSecondaryText(app.subtitleNote, fmt.Sprintf("No subtitles downloaded: %v.", err))
				app.updateControls()
				return
			}
			app.log("Saved the subtitles as " + srtPath)
			choices := []subtitleChoice{{label: "From SubDL: " + filepath.Base(srtPath), srtPath: srtPath, finder: finder}}
			for _, choice := range app.subtitleChoices {
				if choice.srtPath != srtPath {
					choices = append(choices, choice)
				}
			}
			app.setSubtitleChoices(choices, 0, fmt.Sprintf("Downloaded for %s: %s. They're checked against the audio when you clean. "+
				"Press Download again to try a different one.", finder.title, release))
		})
	}()
}

func (app *SwearKillerApp) setOutputPath(outputPath string) {
	app.outputPath = outputPath
	app.outputName.SetText(filepath.Base(outputPath))
	app.outputName.Show()
	setSecondaryText(app.outputFolder, tildePath(filepath.Dir(outputPath)))
}

// chooseOutput asks where to save the clean copy.
func (app *SwearKillerApp) chooseOutput() {
	onPicked := func(outputPath string) {
		validExtensions := []string{".mp4", ".mkv", ".mov", ".m4v"}
		hasValidExtension := false
		for _, ext := range validExtensions {
			if strings.EqualFold(filepath.Ext(outputPath), ext) {
				hasValidExtension = true
			}
		}
		if !hasValidExtension {
			outputPath += ".mp4"
		}
		app.setOutputPath(outputPath)
	}
	if runtime.GOOS != "darwin" {
		d := dialog.NewFileSave(func(writer fyne.URIWriteCloser, err error) {
			if err != nil || writer == nil {
				return
			}
			writer.Close()
			onPicked(writer.URI().Path())
		}, app.myWindow)
		d.SetFileName(filepath.Base(app.outputPath))
		d.Resize(fyne.NewSize(900, 600))
		d.Show()
		return
	}
	app.runChooser(`on run argv
	activate
	return POSIX path of (choose file name with prompt (item 1 of argv) default name (item 2 of argv) default location (POSIX file (item 3 of argv)))
end run`, []string{"Save the clean copy as", filepath.Base(app.outputPath), filepath.Dir(app.outputPath)}, onPicked)
}

// chooseShow scans the picked folder for episodes and lists what's left to clean.
func (app *SwearKillerApp) chooseShow(root string) {
	episodes, skippedExtras, err := findEpisodes(root)
	if err != nil {
		dialog.ShowError(fmt.Errorf("couldn't look through %s: %v", root, err), app.myWindow)
		return
	}
	var todo []string
	for _, episode := range episodes {
		if !fileExists(cleanOutputPath(episode)) {
			todo = append(todo, episode)
		}
	}
	app.showRoot, app.showTodo = root, todo
	app.showName.SetText(filepath.Base(root))
	app.showName.Show()
	setSecondaryText(app.showFolder, tildePath(filepath.Dir(root)))

	switch {
	case len(episodes) == 0:
		app.episodesText.SetText("No episodes found.")
	case len(todo) == 0:
		app.episodesText.SetText(fmt.Sprintf("All %d episodes are already cleaned.", len(episodes)))
	case len(todo) == 1:
		app.episodesText.SetText(fmt.Sprintf("1 to clean: %s", filepath.Base(todo[0])))
	default:
		first, last := episodeCode(filepath.Base(todo[0])), episodeCode(filepath.Base(todo[len(todo)-1]))
		app.episodesText.SetText(fmt.Sprintf("%d to clean, %s to %s, in order", len(todo), first, last))
	}
	app.episodesText.Show()
	var details []string
	if done := len(episodes) - len(todo); done > 0 && len(todo) > 0 {
		details = append(details, fmt.Sprintf("%d already cleaned", done))
	}
	switch {
	case skippedExtras == 1:
		details = append(details, "1 other video without an episode code (like S01E01) is skipped")
	case skippedExtras > 1:
		details = append(details, fmt.Sprintf("%d other videos without an episode code (like S01E01) are skipped", skippedExtras))
	}
	if len(episodes) == 0 {
		details = append(details, "Episode files need a code like S01E01 in their names.")
	}
	if len(details) > 0 {
		setSecondaryText(app.episodesNote, strings.Join(details, ". ")+".")
	} else {
		app.episodesNote.Hide()
	}
	app.updateControls()
}

func (app *SwearKillerApp) updateShowSubtitlesText() {
	if app.subdlAPIKey == "" {
		app.showSubtitlesText.SetText("Each episode's own subtitles (built in, or an .srt next to it). Add a SubDL key in Settings to download any that are missing.")
		return
	}
	app.showSubtitlesText.SetText("Each episode's own subtitles, or downloaded from SubDL when it has none. Downloads are checked against the audio.")
}

func (app *SwearKillerApp) startCleaning() {
	if app.isShowMode() {
		app.cleanFolder(app.showRoot, app.showTodo)
		return
	}
	app.cleanVideo()
}

// cleanRunOptions reads the options shared by both kinds of cleaning.
func (app *SwearKillerApp) cleanRunOptions() (offset float64, isWordLevel bool, swears []string) {
	offset, _ = parseOffset(app.offsetEntry.Text) // the Clean button is disabled while it's invalid
	return offset, app.wordLevelMute.Checked && whisperSetupProblem() == "", append([]string(nil), app.swears...)
}

// cleanVideo cleans the chosen video with the chosen subtitles.
func (app *SwearKillerApp) cleanVideo() {
	offset, isWordLevel, swears := app.cleanRunOptions()
	scenes, _ := parseSkipScenes(app.scenesEntry.Text) // the Clean button is disabled while it's invalid
	scenes = mergeSegments(scenes)
	videoPath, outputPath := app.videoPath, app.outputPath
	choice := app.subtitleChoices[app.subtitleSelect.SelectedIndex()]
	name := filepath.Base(videoPath)

	app.clearLog()
	app.log("Video: " + videoPath)
	app.log("Subtitles: " + choice.label)
	app.log("Saving to: " + outputPath)
	app.setRunning(true)
	app.showStatus(fmt.Sprintf("Finding the swears in %s…", name), -1)

	go func() {
		runID := app.history.startRun(videoPath)
		videoID := app.history.startVideo(runID, videoPath, outputPath)
		var runLog strings.Builder
		logf := func(message string) {
			runLog.WriteString(message + "\n")
			fyne.Do(func() { app.log(message) })
		}
		err := cleanWithSubtitles(videoPath, outputPath, choice, swears, offset, isWordLevel, logf, func(fraction, remaining float64) {
			fyne.Do(func() {
				app.showStatus(fmt.Sprintf("Muting %s, %s", name, formatTimeLeft(remaining)), fraction)
			})
		})
		if err == nil && len(scenes) > 0 {
			edlPath, edlErr := writeSkipFile(outputPath, scenes)
			if edlErr != nil {
				err = fmt.Errorf("the clean copy was saved, but the scenes to skip couldn't be: %v", edlErr)
			} else {
				logf(fmt.Sprintf("Saved %d scenes to skip in %s. Keep it in the same folder as the clean copy.", len(scenes), filepath.Base(edlPath)))
			}
		}

		summary := "Saved " + filepath.Base(outputPath)
		if err != nil {
			app.history.finishVideo(videoID, "failed", err.Error(), runLog.String())
			app.history.finishRun(runID, "finished", "Cleaned 0 of 1 videos.")
			logf(fmt.Sprintf("❌ Failed: %v", err))
			summary = "Couldn't clean " + name
		} else {
			logf("✅ " + summary)
			app.history.finishVideo(videoID, "cleaned", "", runLog.String())
			app.history.finishRun(runID, "finished", "Cleaned 1 of 1 videos.")
		}
		fyne.CurrentApp().SendNotification(fyne.NewNotification("Swear Killer finished", summary))
		fyne.Do(func() {
			if err != nil {
				app.showResult(summary+". The log below says why.", theme.NewErrorThemedResource(theme.ErrorIcon()))
			} else {
				app.showResult(summary+".", theme.NewSuccessThemedResource(theme.ConfirmIcon()))
			}
			app.setRunning(false)
		})
	}()
}

// cleanWithSubtitles reads the chosen subtitles (extracting a built-in track
// first) and writes the clean copy. With no swears found, nothing is written.
func cleanWithSubtitles(videoPath, outputPath string, choice subtitleChoice, swears []string, offset float64, isWordLevel bool,
	logf func(string), onProgress func(fraction, remaining float64)) error {
	srtPath := choice.srtPath
	if choice.track != nil {
		tempDir, err := os.MkdirTemp("", "swear-killer-video-")
		if err != nil {
			return fmt.Errorf("creating temp folder: %v", err)
		}
		defer os.RemoveAll(tempDir)
		srtPath = filepath.Join(tempDir, "subtitles.srt")
		if err := extractEmbeddedSubtitle(videoPath, choice.track.Index, srtPath); err != nil {
			return fmt.Errorf("couldn't read the built-in subtitles (%v). Choose an .srt file instead", err)
		}
	}
	allCues, err := parseSRTFile(srtPath)
	if err != nil {
		return err
	}
	if choice.finder != nil {
		tries := 1
		fetchNext := func() (string, error) {
			if tries >= subdlMaxAttempts {
				return "", fmt.Errorf("tried %d different subtitles from SubDL and none matched the audio. Choose an .srt file made for this release", tries)
			}
			tries++
			next, _, err := choice.finder.fetchNext(logf)
			return next, err
		}
		if allCues, err = alignSubtitles(videoPath, srtPath, shiftCues(allCues, offset), offset, fetchNext, logf); err != nil {
			return err
		}
		offset = 0 // already applied to allCues
	}
	cues := swearCues(allCues, swears, offset)
	logf(fmt.Sprintf("Found %d subtitle lines with swears", len(cues)))
	if len(cues) == 0 {
		return errors.New("no swears were found in the subtitles, so no clean copy was made. If the video does have swearing, check that the subtitles are the right ones and in English")
	}
	return muteSwears(videoPath, outputPath, cues, swears, isWordLevel, logf, onProgress)
}

// muteSwears writes outputPath: the video with each swear in cues muted, either
// just the word (isWordLevel) or the whole subtitle line. FFmpeg writes to a
// ".partial" file that's renamed once finished, so quitting mid-way never
// leaves a half-done "-CLEAN" file that a later run would mistake for finished.
func muteSwears(videoPath, outputPath string, cues []SwearCue, swears []string, isWordLevel bool,
	logf func(string), onProgress func(fraction, remaining float64)) error {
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

// cleanFolder cleans each episode in order on a background goroutine.
func (app *SwearKillerApp) cleanFolder(root string, episodes []string) {
	offset, isWordLevel, swears := app.cleanRunOptions()
	app.clearLog()
	app.log(fmt.Sprintf("Show: %s", root))
	if app.wordLevelMute.Checked && !isWordLevel {
		app.log("Muting whole subtitle lines, because speech recognition isn't set up.")
	}
	var fetcher *subtitleFetcher
	if app.subdlAPIKey != "" {
		fetcher = newSubtitleFetcher(app.subdlAPIKey)
	} else {
		app.log("No SubDL API key in Settings, so missing subtitles won't be downloaded.")
	}
	app.setRunning(true)

	go func() {
		runID := app.history.startRun(root)
		var cleaned int
		var skipped []string
		isStopped := false
		for i, video := range episodes {
			name, _ := filepath.Rel(root, video)
			status := fmt.Sprintf("Episode %d of %d: %s", i+1, len(episodes), filepath.Base(video))
			var episodeLog strings.Builder
			logf := func(message string) {
				episodeLog.WriteString(message + "\n")
				fyne.Do(func() { app.log("   " + message) })
			}
			fyne.Do(func() {
				app.log(fmt.Sprintf("\n▶ %d/%d  %s", i+1, len(episodes), name))
				app.showStatus(status+"\nFinding the swears…", -1)
			})

			outputPath := cleanOutputPath(video)
			videoID := app.history.startVideo(runID, video, outputPath)
			err := app.cleanEpisode(video, outputPath, swears, offset, isWordLevel, fetcher, logf, func(fraction, remaining float64) {
				fyne.Do(func() {
					app.showStatus(fmt.Sprintf("%s\nMuting, %s", status, formatTimeLeft(remaining)), fraction)
				})
			})
			if err == nil {
				cleaned++
				logf("✅ Saved " + filepath.Base(outputPath))
				app.history.finishVideo(videoID, "cleaned", "", episodeLog.String())
				continue
			}
			app.history.finishVideo(videoID, "failed", err.Error(), episodeLog.String())
			logf(fmt.Sprintf("❌ Failed: %v", err))
			if !app.askToSkipFailedEpisode(name, err) {
				isStopped = true
				break
			}
			skipped = append(skipped, name)
		}

		summary := fmt.Sprintf("Cleaned %d of %d episodes.", cleaned, len(episodes))
		if len(skipped) > 0 {
			summary += fmt.Sprintf(" Skipped %d (see the log).", len(skipped))
		}
		if fetcher != nil && fetcher.downloads > 0 {
			summary += fmt.Sprintf(" Used %d SubDL downloads.", fetcher.downloads)
		}
		if isStopped {
			app.history.finishRun(runID, "stopped", summary)
			summary = "Stopped after a failure. " + summary
		} else {
			app.history.finishRun(runID, "finished", summary)
		}
		fyne.CurrentApp().SendNotification(fyne.NewNotification("Swear Killer finished", summary))
		fyne.Do(func() {
			app.log("\n=== " + summary)
			if isStopped {
				app.log("Clean the show again to resume; finished episodes are skipped.")
			}
			for _, name := range skipped {
				app.log("   Skipped: " + name)
			}
			icon := theme.NewSuccessThemedResource(theme.ConfirmIcon())
			if isStopped || len(skipped) > 0 {
				icon = theme.NewWarningThemedResource(theme.WarningIcon())
			}
			app.showResult(summary, icon)
			app.setRunning(false)
			app.chooseShow(root)
		})
	}()
}

// runChooser runs an AppleScript file panel off the UI thread (osascript
// blocks until it closes) and calls onPicked with the chosen path.
func (app *SwearKillerApp) runChooser(script string, args []string, onPicked func(path string)) {
	go func() {
		output, err := exec.Command("osascript", append([]string{"-e", script}, args...)...).Output()
		if err != nil {
			var exitErr *exec.ExitError
			// "User canceled" (-128) is a normal cancel, not an error.
			if errors.As(err, &exitErr) && strings.Contains(string(exitErr.Stderr), "-128") {
				return
			}
			fyne.Do(func() { app.log(fmt.Sprintf("Error opening file chooser: %v", err)) })
			return
		}
		path := filepath.Clean(strings.TrimSpace(string(output)))
		fyne.Do(func() { onPicked(path) })
	}()
}

func videoStatusIcon(status string) fyne.Resource {
	switch status {
	case "cleaned":
		return theme.NewSuccessThemedResource(theme.ConfirmIcon())
	case "failed":
		return theme.NewErrorThemedResource(theme.ErrorIcon())
	case "interrupted":
		return theme.NewWarningThemedResource(theme.WarningIcon())
	}
	return theme.NewPrimaryThemedResource(theme.MediaPlayIcon())
}

func runStatusIcon(run runRecord) fyne.Resource {
	switch {
	case run.Outcome == "running":
		return theme.NewPrimaryThemedResource(theme.MediaPlayIcon())
	case run.Failed > 0 || run.Outcome != "finished":
		return theme.NewWarningThemedResource(theme.WarningIcon())
	}
	return theme.NewSuccessThemedResource(theme.ConfirmIcon())
}

// buildHistoryTab lists past runs. Picking a run lists its videos, and picking
// a video shows what happened to it, including any error. reload re-reads the
// database.
func (app *SwearKillerApp) buildHistoryTab() (content fyne.CanvasObject, reload func()) {
	if app.history == nil {
		unavailable := widget.NewLabel("The cleaning history couldn't be opened. The log on the Clean tab says why.")
		unavailable.Wrapping = fyne.TextWrapWord
		return container.NewPadded(unavailable), func() {}
	}

	var runs []runRecord
	var videos []videoRecord
	var selectedRunID int64
	showError := func(err error) {
		dialog.ShowError(fmt.Errorf("couldn't read the cleaning history: %v", err), app.myWindow)
	}

	detailsTitle := widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	detailsTitle.Wrapping = fyne.TextWrapWord
	detailsIcon := widget.NewIcon(nil)
	detailsStatus := widget.NewLabel("")
	detailsStatus.Wrapping = fyne.TextWrapWord
	detailsBody := widget.NewLabel("")
	detailsBody.Wrapping = fyne.TextWrapWord
	detailsBody.Selectable = true
	showDetails := func(title string, icon fyne.Resource, status, body string) {
		detailsTitle.SetText(title)
		detailsIcon.SetResource(icon)
		detailsIcon.Hidden = icon == nil
		detailsStatus.SetText(status)
		detailsStatus.Hidden = status == ""
		detailsBody.SetText(body)
	}
	details := container.NewVScroll(container.NewVBox(
		detailsTitle,
		container.NewBorder(nil, nil, container.NewCenter(detailsIcon), nil, detailsStatus),
		detailsBody,
	))

	videoList := widget.NewList(
		func() int { return len(videos) },
		func() fyne.CanvasObject {
			name := widget.NewLabel("")
			name.Truncation = fyne.TextTruncateEllipsis
			return container.NewBorder(nil, nil, widget.NewIcon(nil), nil, name)
		},
		func(id widget.ListItemID, item fyne.CanvasObject) {
			row := item.(*fyne.Container).Objects
			row[0].(*widget.Label).SetText(filepath.Base(videos[id].VideoPath))
			row[1].(*widget.Icon).SetResource(videoStatusIcon(videos[id].Status))
		},
	)
	videoList.OnSelected = func(id widget.ListItemID) {
		video := videos[id]
		showDetails(filepath.Base(video.VideoPath), videoStatusIcon(video.Status), videoStatusText[video.Status], describeVideo(video))
	}

	onlyProblems := widget.NewCheck("Show only problems", nil)
	runList := widget.NewList(
		func() int { return len(runs) },
		func() fyne.CanvasObject {
			name := widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
			name.Truncation = fyne.TextTruncateEllipsis
			summary := secondaryText("")
			summary.Wrapping = fyne.TextWrapOff
			summary.Truncation = fyne.TextTruncateEllipsis
			return container.NewBorder(nil, nil, widget.NewIcon(nil), nil, tightStack(name, summary))
		},
		func(id widget.ListItemID, item fyne.CanvasObject) {
			row := item.(*fyne.Container).Objects
			lines := row[0].(*fyne.Container).Objects
			lines[0].(*widget.Label).SetText(filepath.Base(runs[id].Path))
			setSecondaryText(lines[1].(*widget.RichText), describeRun(runs[id]))
			row[1].(*widget.Icon).SetResource(runStatusIcon(runs[id]))
		},
	)
	runList.OnSelected = func(id widget.ListItemID) {
		run := runs[id]
		selectedRunID = run.ID
		var err error
		if videos, err = app.history.runVideos(run.ID, onlyProblems.Checked); err != nil {
			showError(err)
		}
		videoList.UnselectAll()
		videoList.Refresh()
		videoList.ScrollToTop()
		showDetails(filepath.Base(run.Path), runStatusIcon(run), describeRun(run),
			fmt.Sprintf("%s\n\n%s\n\nPick a video above to see what happened to it.", run.Path, run.Summary))
		if len(videos) == 1 {
			videoList.Select(0)
		}
	}

	reload = func() {
		var err error
		if runs, err = app.history.recentRuns(onlyProblems.Checked); err != nil {
			showError(err)
		}
		videos = nil
		runList.UnselectAll()
		runList.Refresh()
		videoList.Refresh()
		switch {
		case len(runs) == 0 && onlyProblems.Checked:
			showDetails("No problems", nil, "", "Every video so far was cleaned without errors.")
		case len(runs) == 0:
			showDetails("Nothing cleaned yet", nil, "", "Each video or show you clean is recorded here, including what went wrong if something fails.")
		default:
			showDetails("", nil, "", "Pick a run on the left to see its videos.")
		}
		for i, run := range runs {
			if run.ID == selectedRunID {
				runList.Select(i)
				return
			}
		}
		if len(runs) > 0 {
			runList.Select(0) // the latest run
		}
	}
	onlyProblems.OnChanged = func(bool) { reload() }

	toolbar := container.NewBorder(nil, nil, nil, widget.NewButtonWithIcon("Refresh", theme.ViewRefreshIcon(), reload), onlyProblems)
	videoPane := container.NewVSplit(videoList, details)
	videoPane.Offset = 0.35
	panes := container.NewHSplit(runList, videoPane)
	panes.Offset = 0.34
	return container.NewPadded(container.NewBorder(toolbar, nil, nil, nil, panes)), reload
}

// parseSwearList reads the swear list editor: one word or phrase per line.
func parseSwearList(text string) []string {
	swears := []string{}
	for _, line := range strings.Split(text, "\n") {
		if word := strings.TrimSpace(line); word != "" {
			swears = append(swears, word)
		}
	}
	return swears
}

// buildSettingsTab edits the SubDL key and swear list. Changes are saved as
// they're made.
func (app *SwearKillerApp) buildSettingsTab() fyne.CanvasObject {
	saveProblem := widget.NewLabel("")
	saveProblem.Importance = widget.DangerImportance
	saveProblem.Wrapping = fyne.TextWrapWord
	saveProblem.Hide()
	save := func() {
		if err := app.saveSettings(); err != nil {
			saveProblem.SetText(fmt.Sprintf("Couldn't save your settings: %v", err))
			saveProblem.Show()
			return
		}
		saveProblem.Hide()
	}

	keyEntry := widget.NewPasswordEntry()
	keyEntry.SetText(app.subdlAPIKey)
	keyEntry.SetPlaceHolder("Paste your SubDL API key")
	keyEntry.OnChanged = func(text string) {
		app.subdlAPIKey = strings.TrimSpace(text)
		app.updateShowSubtitlesText()
		save()
	}
	keyPage, _ := url.Parse(subdlKeyPage)

	swearEntry := widget.NewMultiLineEntry()
	swearEntry.SetText(strings.Join(app.swears, "\n"))
	swearEntry.OnChanged = func(text string) {
		app.swears = parseSwearList(text)
		save()
	}
	resetButton := widget.NewButton("Reset to Defaults", func() {
		swearEntry.SetText(strings.Join(defaultSwears, "\n"))
	})
	addWords := func(words []string) {
		swears := parseSwearList(swearEntry.Text)
		isListed := make(map[string]bool, len(swears))
		for _, swear := range swears {
			isListed[strings.ToLower(swear)] = true
		}
		for _, word := range words {
			if !isListed[word] {
				swears = append(swears, word)
			}
		}
		swearEntry.SetText(strings.Join(swears, "\n"))
	}
	addSwearsButton := widget.NewButton("Add Common Swears", func() { addWords(commonSwears) })
	addBlasphemiesButton := widget.NewButton("Add Blasphemies", func() { addWords(commonBlasphemies) })

	heading := func(text string) *widget.Label {
		return widget.NewLabelWithStyle(text, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	}
	top := container.NewVBox(
		heading("SubDL API key"),
		tightStack(
			keyEntry,
			secondaryText("Used to download subtitles for episodes that have none when cleaning a show."),
		),
		widget.NewHyperlink("Get a free key at subdl.com", keyPage),
		widget.NewSeparator(),
		heading("Swear words"),
		secondaryText(`One word or phrase per line. Only whole words match, so "ass" won't mute "class". `+
			`The Add buttons append a ready-made list, skipping words you already have; delete any you don't want.`),
	)
	bottom := container.NewVBox(saveProblem,
		container.NewHBox(addSwearsButton, addBlasphemiesButton, layout.NewSpacer(), resetButton))
	return container.NewPadded(container.NewBorder(top, bottom, nil, nil, swearEntry))
}
