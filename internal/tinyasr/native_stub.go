//go:build !tinyasr || !cgo

package tinyasr

// Supported reports whether this build includes the native library.
func Supported() bool { return false }

// Open loads a model pack and the voice detector it needs.
func Open(modelPath, vadPath string) (Recognizer, error) { return nil, ErrUnsupported }

// OpenDetector loads the language identifier.
func OpenDetector(lidPath, vadPath string) (Detector, error) { return nil, ErrUnsupported }
