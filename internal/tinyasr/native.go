//go:build tinyasr && cgo

package tinyasr

/*
#cgo CFLAGS: -I${SRCDIR}/lib
#cgo LDFLAGS: ${SRCDIR}/lib/libtinyasr.a
#cgo linux LDFLAGS: -lm -lpthread -ldl
#cgo windows LDFLAGS: -lws2_32 -luserenv -lntdll -lbcrypt -lkernel32 -lsynchronization
#include <stdlib.h>
#include "tinyasr.h"
#include "tinylid.h"

#ifdef _WIN32
#include <windows.h>
static double catchm_now(void) {
	LARGE_INTEGER f, c;
	QueryPerformanceFrequency(&f);
	QueryPerformanceCounter(&c);
	return (double)c.QuadPart / (double)f.QuadPart;
}
#else
#include <time.h>
static double catchm_now(void) {
	struct timespec t;
	clock_gettime(CLOCK_MONOTONIC, &t);
	return (double)t.tv_sec + (double)t.tv_nsec / 1e9;
}
#endif

static tinyasr_session *catchm_session_new(const tinyasr_models *m, const char *lang, int low_cpu, char *err, size_t n) {
	return tinyasr_session_new(m, lang, catchm_now, 0, low_cpu, err, n);
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"unsafe"
)

const errLen = 512

// Supported reports whether this build includes the native library.
func Supported() bool { return true }

// threads: the library splits a step over the fast cores only gains up
// to about four (its own measurements), and the meeting app the user is
// in needs the rest.
func threads() int { return max(1, min(4, runtime.NumCPU()/2)) }

type recognizer struct{ m *C.tinyasr_models }

// Open loads a model pack and the voice detector it needs.
func Open(modelPath, vadPath string) (Recognizer, error) {
	model, vad := C.CString(modelPath), C.CString(vadPath)
	defer C.free(unsafe.Pointer(model))
	defer C.free(unsafe.Pointer(vad))
	var e [errLen]C.char
	m := C.tinyasr_load_file(model, vad, &e[0], errLen)
	if m == nil {
		return nil, fmt.Errorf("tinyasr: load model: %s", C.GoString(&e[0]))
	}
	C.tinyasr_set_threads(m, C.uint32_t(threads()))
	return &recognizer{m}, nil
}

func (r *recognizer) Close() {
	C.tinyasr_free(r.m)
	r.m = nil
}

type session struct{ s *C.tinyasr_session }

func (r *recognizer) Session(lang string) (Session, error) {
	l := C.CString(lang)
	defer C.free(unsafe.Pointer(l))
	// low_cpu re-reads the open sentence less often: about twice as fast,
	// for slightly rougher sentence ends.
	var low C.int
	if runtime.NumCPU() < 8 {
		low = 1
	}
	var e [errLen]C.char
	s := C.catchm_session_new(r.m, l, low, &e[0], errLen)
	if s == nil {
		return nil, fmt.Errorf("tinyasr: %s", C.GoString(&e[0]))
	}
	return &session{s}, nil
}

func (s *session) Push(pcm []float32) ([]Word, error) {
	if len(pcm) == 0 {
		return nil, nil
	}
	return committed(C.tinyasr_session_push(s.s, (*C.float)(unsafe.Pointer(&pcm[0])), C.size_t(len(pcm))))
}

func (s *session) Finish() ([]Word, error) { return committed(C.tinyasr_session_finish(s.s)) }

func (s *session) Close() {
	C.tinyasr_session_free(s.s)
	s.s = nil
}

// committed picks the final words out of a session's events; partials
// and end-of-turn scores aren't used.
func committed(events *C.char) ([]Word, error) {
	if events == nil {
		return nil, errors.New("tinyasr: the recognizer stopped")
	}
	var evs []struct {
		Type  string `json:"type"`
		Words []Word `json:"words"`
	}
	if err := json.Unmarshal([]byte(C.GoString(events)), &evs); err != nil {
		return nil, fmt.Errorf("tinyasr: read events: %w", err)
	}
	var ws []Word
	for _, e := range evs {
		if e.Type == "commit" {
			ws = append(ws, e.Words...)
		}
	}
	return ws, nil
}

type file struct{ f *C.tinyasr_file }

func (r *recognizer) File(lang string) (File, error) {
	l := C.CString(lang)
	defer C.free(unsafe.Pointer(l))
	var e [errLen]C.char
	f := C.tinyasr_file_new(r.m, l, 0, &e[0], errLen)
	if f == nil {
		return nil, fmt.Errorf("tinyasr: %s", C.GoString(&e[0]))
	}
	return &file{f}, nil
}

func (f *file) Push(pcm []float32) {
	if len(pcm) > 0 {
		C.tinyasr_file_push(f.f, (*C.float)(unsafe.Pointer(&pcm[0])), C.size_t(len(pcm)))
	}
}

func (f *file) Finish() { C.tinyasr_file_finish(f.f) }

func (f *file) Next() ([]Word, error) {
	piece := C.tinyasr_file_next(f.f)
	if piece == nil {
		return nil, nil
	}
	ws := []Word{} // never nil: a silent piece isn't the end
	if err := json.Unmarshal([]byte(C.GoString(piece)), &ws); err != nil {
		return nil, fmt.Errorf("tinyasr: read words: %w", err)
	}
	return ws, nil
}

func (f *file) Close() {
	C.tinyasr_file_free(f.f)
	f.f = nil
}

type detector struct{ m *C.TinylidModel }

// OpenDetector loads the language identifier.
func OpenDetector(lidPath, vadPath string) (Detector, error) {
	lid, err := os.ReadFile(lidPath)
	if err != nil {
		return nil, err
	}
	vad, err := os.ReadFile(vadPath)
	if err != nil {
		return nil, err
	}
	if len(lid) == 0 || len(vad) == 0 {
		return nil, errors.New("tinyasr: empty language model file")
	}
	m := C.tinylid_load((*C.uint8_t)(unsafe.Pointer(&lid[0])), C.size_t(len(lid)))
	if m == nil {
		return nil, errors.New("tinyasr: the language model file is damaged")
	}
	if C.tinylid_set_vad(m, (*C.uint8_t)(unsafe.Pointer(&vad[0])), C.size_t(len(vad))) != 0 {
		C.tinylid_free(m)
		return nil, errors.New("tinyasr: the voice model file is damaged")
	}
	C.tinylid_set_threads(m, C.uint32_t(threads()))
	return &detector{m}, nil
}

func (d *detector) Speech(pcm []float32) int {
	if len(pcm) == 0 {
		return 0
	}
	out := make([]float32, len(pcm))
	n := C.tinylid_speech(d.m, (*C.float)(unsafe.Pointer(&pcm[0])), C.size_t(len(pcm)), (*C.float)(unsafe.Pointer(&out[0])))
	return max(0, int(n))
}

func (d *detector) Detect(pcm []float32, candidates []string) (string, bool) {
	if len(pcm) == 0 {
		return "", false
	}
	c := C.CString(strings.Join(candidates, ","))
	defer C.free(unsafe.Pointer(c))
	var lang [32]C.char
	if C.tinylid_detect(d.m, (*C.float)(unsafe.Pointer(&pcm[0])), C.size_t(len(pcm)), c, &lang[0], 32, nil) != 1 {
		return "", false
	}
	return C.GoString(&lang[0]), true
}

func (d *detector) Close() {
	C.tinylid_free(d.m)
	d.m = nil
}
