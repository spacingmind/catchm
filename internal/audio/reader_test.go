package audio

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// wavFile writes a WAV with a 440 Hz tone at half scale in every channel.
func wavFile(t *testing.T, tag, channels, rate, bits int, seconds float64, extensible bool) string {
	t.Helper()
	var data bytes.Buffer
	for i := 0; i < int(float64(rate)*seconds); i++ {
		v := 0.5 * math.Sin(2*math.Pi*440*float64(i)/float64(rate))
		for c := 0; c < channels; c++ {
			switch {
			case tag == 3:
				binary.Write(&data, binary.LittleEndian, float32(v))
			case bits == 8:
				data.WriteByte(byte(v*127 + 128))
			case bits == 16:
				binary.Write(&data, binary.LittleEndian, int16(v*32767))
			case bits == 24:
				u := uint32(int32(v * (1<<23 - 1)))
				data.Write([]byte{byte(u), byte(u >> 8), byte(u >> 16)})
			}
		}
	}
	var out bytes.Buffer
	out.WriteString("RIFF\x00\x00\x00\x00WAVE")
	out.WriteString("LIST\x03\x00\x00\x00abc\x00") // an odd-sized chunk to skip
	fmtLen, wireTag := 16, tag
	if extensible {
		fmtLen, wireTag = 40, 0xFFFE
	}
	out.WriteString("fmt ")
	binary.Write(&out, binary.LittleEndian, uint32(fmtLen))
	for _, f := range []any{uint16(wireTag), uint16(channels), uint32(rate), uint32(rate * channels * bits / 8), uint16(channels * bits / 8), uint16(bits)} {
		binary.Write(&out, binary.LittleEndian, f)
	}
	if extensible {
		ext := make([]byte, 24)
		ext[0] = 22
		binary.LittleEndian.PutUint16(ext[8:], uint16(tag))
		out.Write(ext)
	}
	out.WriteString("data")
	binary.Write(&out, binary.LittleEndian, uint32(data.Len()))
	out.Write(data.Bytes())
	p := filepath.Join(t.TempDir(), "x.wav")
	if err := os.WriteFile(p, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func readAll(t *testing.T, p string) []float32 {
	t.Helper()
	r, err := OpenWAV(p)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var all []float32
	buf := make([]float32, 777)
	for {
		n, err := r.Read(buf)
		all = append(all, buf[:n]...)
		if err == io.EOF {
			return all
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// Every format comes out as the same 16 kHz mono tone.
func TestReaderFormats(t *testing.T) {
	cases := []struct {
		name                      string
		tag, channels, rate, bits int
		extensible                bool
	}{
		{"app format", 1, 1, 16000, 16, false},
		{"cd stereo", 1, 2, 44100, 16, false},
		{"studio 24-bit", 1, 2, 48000, 24, true},
		{"float", 3, 1, 48000, 32, false},
		{"phone", 1, 1, 8000, 16, false},
		{"8-bit", 1, 1, 16000, 8, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := readAll(t, wavFile(t, c.tag, c.channels, c.rate, c.bits, 1, c.extensible))
			if len(got) < 15990 || len(got) > 16010 {
				t.Fatalf("samples = %d, want about 16000", len(got))
			}
			var worst float64
			for i := 100; i < len(got)-100; i++ {
				// The averaging window sits half an input step late.
				at := float64(i) / SampleRate
				if c.rate > SampleRate {
					at += 0.5/SampleRate - 0.5/float64(c.rate)
				}
				worst = max(worst, math.Abs(float64(got[i])-0.5*math.Sin(2*math.Pi*440*at)))
			}
			if worst > 0.03 {
				t.Fatalf("worst error = %.3f", worst)
			}
		})
	}
}

// A recording that was never finalized (size 0) is read to its end.
func TestReaderUnfinishedFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.wav")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeHeader(f, 0); err != nil {
		t.Fatal(err)
	}
	f.Write(make([]byte, 3200))
	f.Close()
	if got := readAll(t, p); len(got) != 1600 {
		t.Fatalf("samples = %d, want 1600", len(got))
	}
}

func TestReaderRejectsOthers(t *testing.T) {
	for name, body := range map[string]string{"empty": "", "mp3": "ID3\x03aaaaaaaaaaaaaaaa", "no data": "RIFF\x00\x00\x00\x00WAVE"} {
		p := filepath.Join(t.TempDir(), "x.wav")
		os.WriteFile(p, []byte(body), 0o600)
		if r, err := OpenWAV(p); err == nil {
			r.Close()
			t.Errorf("%s: opened", name)
		}
	}
}
