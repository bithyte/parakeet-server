package audio

import (
	"encoding/binary"
	"io"
	"math"
)

// ChunkConfig holds the chunk length bounds and silence parameters, all in
// seconds except SilenceDB (dBFS).
type ChunkConfig struct {
	ChunkMin, ChunkMax, SilenceDB, SilenceS float64
}

// Chunk is a piece of the input. Offset is in seconds from the start of the
// input.
type Chunk struct {
	Offset float64
	PCM    []float32
}

// Chunker splits a stream of little-endian float32 mono 16 kHz PCM into
// chunks no longer than ChunkMax, cutting at silences where possible. It
// holds at most ChunkMax seconds (plus one sample) in memory.
type Chunker struct {
	r       io.Reader
	cfg     ChunkConfig
	buf     []float32 // buffered samples, cap is maxSamples+1
	scratch []byte
	nbytes  int   // bytes held at the front of scratch (a partial float)
	samples int64 // total samples read
	emitted int64 // samples already returned in chunks
	eof     bool
}

// NewChunker returns a Chunker reading raw PCM from r.
func NewChunker(r io.Reader, cfg ChunkConfig) *Chunker {
	maxSamples := int(cfg.ChunkMax * SampleRate)
	return &Chunker{
		r:       r,
		cfg:     cfg,
		buf:     make([]float32, 0, maxSamples+1),
		scratch: make([]byte, 64*1024),
	}
}

// Samples returns the number of samples read so far.
func (c *Chunker) Samples() int64 { return c.samples }

// fill reads until the buffer is full or the reader is exhausted.
func (c *Chunker) fill() error {
	for !c.eof && len(c.buf) < cap(c.buf) {
		limit := min(len(c.scratch), (cap(c.buf)-len(c.buf))*4)
		n, err := c.r.Read(c.scratch[c.nbytes:limit])
		c.nbytes += n
		whole := c.nbytes / 4
		for i := 0; i < whole; i++ {
			bits := binary.LittleEndian.Uint32(c.scratch[i*4:])
			c.buf = append(c.buf, math.Float32frombits(bits))
		}
		c.samples += int64(whole)
		c.nbytes = copy(c.scratch, c.scratch[whole*4:c.nbytes])
		if err == io.EOF {
			c.eof = true // a trailing partial float is dropped
		} else if err != nil {
			return err
		}
	}
	return nil
}

// Next returns the next chunk, or io.EOF after the last one. Any other read
// error is returned as is.
func (c *Chunker) Next() (Chunk, error) {
	if err := c.fill(); err != nil {
		return Chunk{}, err
	}
	if len(c.buf) == 0 {
		return Chunk{}, io.EOF
	}
	n := len(c.buf)
	if n == cap(c.buf) {
		// More than ChunkMax is buffered, so a cut is needed.
		sil := DetectSilences(c.buf, c.cfg.SilenceDB, c.cfg.SilenceS)
		cut := NextCut(float64(n)/SampleRate, sil, c.cfg.ChunkMin, c.cfg.ChunkMax)
		n = min(max(int(math.Round(cut*SampleRate)), 1), n-1)
	}
	chunk := Chunk{
		Offset: float64(c.emitted) / SampleRate,
		PCM:    append([]float32(nil), c.buf[:n]...),
	}
	c.emitted += int64(n)
	c.buf = c.buf[:copy(c.buf, c.buf[n:])]
	return chunk, nil
}

// frameSamples is the 25 ms frame SuspiciousEmpty measures energy over.
const frameSamples = SampleRate / 40

// SuspiciousEmpty reports whether an empty transcript for pcm looks wrong:
// at least 10 s of audio with more than half its 25 ms frames having an RMS
// above silenceDB. Frames, not samples: speech keeps under half its samples
// above the threshold even when it fills the whole chunk.
func SuspiciousEmpty(pcm []float32, silenceDB float64) bool {
	if len(pcm) < 10*SampleRate {
		return false
	}
	thr := float64(amplitudeThreshold(silenceDB))
	frames, loud := 0, 0
	for start := 0; start < len(pcm); start += frameSamples {
		frame := pcm[start:min(start+frameSamples, len(pcm))]
		var sum float64
		for _, x := range frame {
			sum += float64(x) * float64(x)
		}
		frames++
		if math.Sqrt(sum/float64(len(frame))) > thr {
			loud++
		}
	}
	return loud*2 > frames
}
