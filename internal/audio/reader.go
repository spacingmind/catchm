package audio

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
)

// Reader streams any common WAV file (integer or float PCM, any rate and
// channel count) as mono float samples at SampleRate, so a long recording
// is never held in memory. Unlike ReadFile it doesn't assume the format
// this app writes: imported files come from anywhere.
type Reader struct {
	f        *os.File
	r        *bufio.Reader
	left     int64 // data bytes not read yet; -1: to the end of the file
	channels int
	bytes    int // per sample
	float    bool
	frame    []byte

	// Resampling: each output sample is the average of the input it
	// covers (rates above SampleRate) or a linear blend of its
	// neighbours (below).
	step      float64 // input frames per output sample
	pos       float64 // input position of the next output sample
	n         float64 // input frames consumed
	prev, cur float64
	started   bool
	eof       bool
}

var errWAV = errors.New("not a WAV file CatchM can read")

// OpenWAV opens path for streaming. Close it when done.
func OpenWAV(path string) (*Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r := &Reader{f: f, r: bufio.NewReaderSize(f, 1<<16)}
	if err := r.header(); err != nil {
		f.Close()
		return nil, err
	}
	return r, nil
}

func (r *Reader) Close() error { return r.f.Close() }

func (r *Reader) header() error {
	var riff [12]byte
	if _, err := io.ReadFull(r.r, riff[:]); err != nil || string(riff[0:4]) != "RIFF" || string(riff[8:12]) != "WAVE" {
		return errWAV
	}
	for {
		var h [8]byte
		if _, err := io.ReadFull(r.r, h[:]); err != nil {
			return errWAV
		}
		size := int64(binary.LittleEndian.Uint32(h[4:]))
		switch string(h[0:4]) {
		case "fmt ":
			if size < 16 || size > 1024 {
				return errWAV
			}
			b := make([]byte, size+size%2)
			if _, err := io.ReadFull(r.r, b); err != nil {
				return errWAV
			}
			if err := r.format(b); err != nil {
				return err
			}
		case "data":
			if r.channels == 0 {
				return errWAV
			}
			r.left = size
			// A recording cut short (a crash, a stream) has no final size.
			if size == 0 || size == math.MaxUint32 {
				r.left = -1
			}
			return nil
		default:
			if _, err := io.CopyN(io.Discard, r.r, size+size%2); err != nil {
				return errWAV
			}
		}
	}
}

func (r *Reader) format(b []byte) error {
	tag := binary.LittleEndian.Uint16(b[0:])
	if tag == 0xFFFE && len(b) >= 26 { // extensible: the real format follows
		tag = binary.LittleEndian.Uint16(b[24:])
	}
	r.channels = int(binary.LittleEndian.Uint16(b[2:]))
	rate := binary.LittleEndian.Uint32(b[4:])
	bits := int(binary.LittleEndian.Uint16(b[14:]))
	r.bytes, r.float = bits/8, tag == 3
	ok := (tag == 1 && (bits == 8 || bits == 16 || bits == 24 || bits == 32)) || (tag == 3 && (bits == 32 || bits == 64))
	if !ok || r.channels < 1 || r.channels > 32 || rate < 1000 || rate > 768000 {
		return fmt.Errorf("%w (format %d, %d bits)", errWAV, tag, bits)
	}
	r.frame = make([]byte, r.channels*r.bytes)
	r.step = float64(rate) / SampleRate
	return nil
}

// next reads one input frame, mixed down to mono.
func (r *Reader) next() (float64, bool) {
	if r.eof || (r.left >= 0 && r.left < int64(len(r.frame))) {
		r.eof = true
		return 0, false
	}
	if _, err := io.ReadFull(r.r, r.frame); err != nil {
		r.eof = true
		return 0, false
	}
	if r.left >= 0 {
		r.left -= int64(len(r.frame))
	}
	var sum float64
	for c := 0; c < r.channels; c++ {
		b := r.frame[c*r.bytes:]
		switch {
		case r.float && r.bytes == 8:
			sum += math.Float64frombits(binary.LittleEndian.Uint64(b))
		case r.float:
			sum += float64(math.Float32frombits(binary.LittleEndian.Uint32(b)))
		case r.bytes == 1:
			sum += (float64(b[0]) - 128) / 128
		case r.bytes == 2:
			sum += float64(int16(binary.LittleEndian.Uint16(b))) / (1 << 15)
		case r.bytes == 3:
			sum += float64(int32(uint32(b[0])<<8|uint32(b[1])<<16|uint32(b[2])<<24)) / (1 << 31)
		default:
			sum += float64(int32(binary.LittleEndian.Uint32(b))) / (1 << 31)
		}
	}
	return sum / float64(r.channels), true
}

// Read fills out with samples in [-1, 1] and returns how many; io.EOF
// once there are none left.
func (r *Reader) Read(out []float32) (int, error) {
	for i := range out {
		v, ok := r.sample()
		if !ok {
			if i == 0 {
				return 0, io.EOF
			}
			return i, nil
		}
		out[i] = float32(max(-1, min(1, v)))
	}
	return len(out), nil
}

func (r *Reader) sample() (float64, bool) {
	if r.step == 1 {
		return r.next()
	}
	if r.step < 1 {
		return r.blend()
	}
	// Average the input frames in [pos, pos+step), the ones at the edges
	// weighted by how much of them falls inside.
	end := r.pos + r.step
	var sum, weight float64
	for {
		if !r.started || r.n <= r.pos {
			v, ok := r.next()
			if !ok {
				break
			}
			r.cur, r.started = v, true
			r.n++
		}
		w := min(end, r.n) - r.pos
		sum += r.cur * w
		weight += w
		r.pos += w
		if r.n >= end-1e-9 {
			break
		}
	}
	r.pos = end
	if weight == 0 {
		return 0, false
	}
	return sum / weight, true
}

func (r *Reader) blend() (float64, bool) {
	if !r.started {
		v, ok := r.next()
		if !ok {
			return 0, false
		}
		r.prev, r.cur, r.started = v, v, true
		if v, ok := r.next(); ok {
			r.cur = v
		}
	}
	for r.pos >= r.n+1 {
		v, ok := r.next()
		if !ok {
			return 0, false
		}
		r.prev, r.cur = r.cur, v
		r.n++
	}
	f := r.pos - r.n
	r.pos += r.step
	return r.prev*(1-f) + r.cur*f, true
}
