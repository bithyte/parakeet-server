package audio

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
	"testing"
	"testing/iotest"
)

// sine returns seconds of a 440 Hz tone at amplitude 0.5.
func sine(seconds float64) []float32 {
	pcm := make([]float32, int(seconds*SampleRate))
	for i := range pcm {
		pcm[i] = float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/SampleRate))
	}
	return pcm
}

func pcmBytes(t *testing.T, pcm []float32) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	if err := binary.Write(&b, binary.LittleEndian, pcm); err != nil {
		t.Fatal(err)
	}
	return &b
}

func collect(t *testing.T, c *Chunker) []Chunk {
	t.Helper()
	var out []Chunk
	for {
		ch, err := c.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, ch)
	}
}

func TestChunkerShortInputIsOneChunk(t *testing.T) {
	c := NewChunker(pcmBytes(t, sine(5)), ChunkConfig{60, 120, -35, 0.3})
	ch, err := c.Next()
	if err != nil {
		t.Fatal(err)
	}
	if ch.Offset != 0 || len(ch.PCM) != 80000 {
		t.Fatalf("offset %v len %d", ch.Offset, len(ch.PCM))
	}
	if _, err := c.Next(); err != io.EOF {
		t.Fatalf("got %v, want io.EOF", err)
	}
}

func TestChunkerEmptyInput(t *testing.T) {
	c := NewChunker(bytes.NewReader(nil), ChunkConfig{60, 120, -35, 0.3})
	if _, err := c.Next(); err != io.EOF {
		t.Fatalf("got %v, want io.EOF", err)
	}
	if c.Samples() != 0 {
		t.Fatalf("Samples = %d", c.Samples())
	}
}

func TestChunkerExactlyMaxIsOneChunk(t *testing.T) {
	c := NewChunker(pcmBytes(t, sine(120)), ChunkConfig{60, 120, -35, 0.3})
	chunks := collect(t, c)
	if len(chunks) != 1 || len(chunks[0].PCM) != 120*SampleRate {
		t.Fatalf("got %d chunks", len(chunks))
	}
}

func TestChunkerTrailingPartialFloatDropped(t *testing.T) {
	b := pcmBytes(t, sine(1))
	b.Write([]byte{1, 2, 3})
	c := NewChunker(b, ChunkConfig{60, 120, -35, 0.3})
	chunks := collect(t, c)
	if len(chunks) != 1 || len(chunks[0].PCM) != SampleRate || c.Samples() != SampleRate {
		t.Fatalf("got %d chunks, samples %d", len(chunks), c.Samples())
	}
}

func TestChunkerMatchesCutRule(t *testing.T) {
	const total = 300
	pcm := sine(total)
	gaps := []float64{70, 100, 130, 250}
	var sil []Silence
	for _, g := range gaps {
		for i := int(g * SampleRate); i < int((g+1)*SampleRate); i++ {
			pcm[i] = 0
		}
		sil = append(sil, Silence{Start: g, End: g + 1})
	}
	want := append([]float64{0}, cutPoints(total, sil, 60, 120)...)

	c := NewChunker(pcmBytes(t, pcm), ChunkConfig{60, 120, -35, 0.3})
	chunks := collect(t, c)
	if len(chunks) != len(want) {
		t.Fatalf("got %d chunks, want %d", len(chunks), len(want))
	}
	sum := 0
	for i, ch := range chunks {
		// The sine's quiet zero crossings next to a gap widen the detected
		// silence by a sample or two, so allow a millisecond.
		if math.Abs(ch.Offset-want[i]) > 0.001 {
			t.Errorf("chunk %d offset %v, want %v", i, ch.Offset, want[i])
		}
		sum += len(ch.PCM)
	}
	if sum != total*SampleRate || c.Samples() != int64(sum) {
		t.Fatalf("lengths sum to %d, Samples %d", sum, c.Samples())
	}
}

func checkNoSilenceChunks(t *testing.T, chunks []Chunk, total int) {
	t.Helper()
	sum := 0
	for i, ch := range chunks {
		if len(ch.PCM) > 120*SampleRate {
			t.Errorf("chunk %d has %d samples", i, len(ch.PCM))
		}
		if want := float64(i * 120); ch.Offset != want {
			t.Errorf("chunk %d offset %v, want %v", i, ch.Offset, want)
		}
		sum += len(ch.PCM)
	}
	if sum != total*SampleRate {
		t.Fatalf("lengths sum to %d", sum)
	}
}

func TestChunkerBufferNeverExceedsMax(t *testing.T) {
	c := NewChunker(pcmBytes(t, sine(1000)), ChunkConfig{60, 120, -35, 0.3})
	chunks := collect(t, c)
	if len(chunks) != 9 {
		t.Fatalf("got %d chunks", len(chunks))
	}
	checkNoSilenceChunks(t, chunks, 1000)
}

func TestChunkerOneByteReads(t *testing.T) {
	r := iotest.OneByteReader(pcmBytes(t, sine(250)))
	chunks := collect(t, NewChunker(r, ChunkConfig{60, 120, -35, 0.3}))
	if len(chunks) != 3 {
		t.Fatalf("got %d chunks", len(chunks))
	}
	checkNoSilenceChunks(t, chunks, 250)
}

func TestChunkerReadError(t *testing.T) {
	r := io.MultiReader(pcmBytes(t, sine(1)), iotest.ErrReader(io.ErrClosedPipe))
	c := NewChunker(r, ChunkConfig{60, 120, -35, 0.3})
	if _, err := c.Next(); err != io.ErrClosedPipe {
		t.Fatalf("got %v, want io.ErrClosedPipe", err)
	}
}

func TestSuspiciousEmpty(t *testing.T) {
	loud := func(sec int) []float32 { return sine(float64(sec)) }
	if SuspiciousEmpty(loud(9), -35) {
		t.Error("9 s of loud audio should not be suspicious (too short)")
	}
	if !SuspiciousEmpty(loud(12), -35) {
		t.Error("12 s of loud audio should be suspicious")
	}
	if SuspiciousEmpty(make([]float32, 12*SampleRate), -35) {
		t.Error("12 s of zeros should not be suspicious")
	}
	mixed := make([]float32, 12*SampleRate)
	for i := 0; i < len(mixed)*4/10; i++ {
		mixed[i] = 0.5
	}
	if SuspiciousEmpty(mixed, -35) {
		t.Error("40% loud should not be suspicious")
	}
}

// Speech has energy in almost every 20-30 ms frame but many quiet samples
// inside each frame (zero crossings, low parts of the waveform), so fewer than
// half its samples clear the threshold.
func TestSuspiciousEmptyCountsFrames(t *testing.T) {
	pcm := make([]float32, 12*SampleRate)
	for i := range pcm {
		if i%400 < 160 { // 40% of each 25 ms frame is loud
			pcm[i] = 0.5
		}
	}
	if !SuspiciousEmpty(pcm, -35) {
		t.Error("loud energy in every frame should be suspicious even with 40% loud samples")
	}
}
