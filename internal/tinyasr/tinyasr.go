// Package tinyasr runs TinyASR (https://github.com/dkaraush/tinyasr,
// Apache-2.0) inside the app: on-device speech recognition with small
// per-language model packs downloaded on demand.
//
// The recognizer itself is a native library that is only linked with the
// "tinyasr" build tag (see `task tinyasr:lib`); without it Supported
// reports false and Open fails, and everything else still works.
package tinyasr

import "errors"

// ErrUnsupported: this build doesn't include the native library.
var ErrUnsupported = errors.New("TinyASR isn't included in this build of CatchM")

// Word is one recognized word, timed in seconds from the first sample.
type Word struct {
	Text  string  `json:"text"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	// Join: written without a space before it (Chinese, Japanese, …).
	Join bool `json:"join"`
}

// Recognizer is a loaded model pack. Audio everywhere is 16 kHz mono in
// [-1, 1]. Close it only after its sessions and files.
type Recognizer interface {
	// Session recognizes live audio in lang, one of the pack's.
	Session(lang string) (Session, error)
	// File recognizes a recording: slower to answer, more accurate.
	File(lang string) (File, error)
	Close()
}

// Session is live recognition. Push and Finish return the words that
// became final. Not safe for concurrent use.
type Session interface {
	Push(pcm []float32) ([]Word, error)
	Finish() ([]Word, error)
	Close()
}

// File is recognition of a recording fed in pieces: after each Push, and
// after Finish, call Next until it returns nil.
type File interface {
	Push(pcm []float32)
	Finish()
	Next() ([]Word, error)
	Close()
}

// Detector tells which language is spoken.
type Detector interface {
	// Speech is how many samples of pcm are speech.
	Speech(pcm []float32) int
	// Detect returns the likeliest of candidates; false without speech.
	Detect(pcm []float32, candidates []string) (string, bool)
	Close()
}
