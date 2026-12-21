package audio

import (
	"math"
	"testing"
)

// cutPoints loops NextCut the way the reference cut_points does: after each
// cut the silences are shifted by it and those before it are dropped.
func cutPoints(duration float64, sil []Silence, min, max float64) []float64 {
	cuts := []float64{}
	start := 0.0
	for duration-start > max {
		var rest []Silence
		for _, s := range sil {
			if s.End-start > 0 {
				rest = append(rest, Silence{s.Start - start, s.End - start, s.Open})
			}
		}
		cut := start + NextCut(duration-start, rest, min, max)
		cuts = append(cuts, cut)
		start = cut
	}
	return cuts
}

func assertCuts(t *testing.T, got, want []float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if math.Abs(got[i]-want[i]) > 1e-9 {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestCutShortAudioIsOneChunk(t *testing.T) {
	assertCuts(t, cutPoints(120, nil, 60, 120), []float64{})
}

func TestCutNoSilenceGivesHardCuts(t *testing.T) {
	assertCuts(t, cutPoints(300, nil, 60, 120), []float64{120, 240})
}

func TestCutAtLastSilenceInWindow(t *testing.T) {
	sil := []Silence{{70, 71, false}, {100, 101, false}, {130, 131, false}}
	assertCuts(t, cutPoints(250, sil, 60, 120), []float64{100.5, 220.5})
}

func TestCutSilenceBeforeMinIgnored(t *testing.T) {
	assertCuts(t, cutPoints(200, []Silence{{10, 12, false}}, 60, 120), []float64{120})
}

func TestCutEveryChunkAtMostMax(t *testing.T) {
	var sil []Silence
	for i := 1; i < 500; i++ {
		sil = append(sil, Silence{float64(7 * i), float64(7*i) + 0.5, false})
	}
	cuts := cutPoints(3600, sil, 60, 120)
	if len(cuts) == 0 {
		t.Fatal("expected cuts")
	}
	prev := 0.0
	for _, c := range cuts {
		if d := c - prev; d <= 0 || d > 120 {
			t.Fatalf("chunk %v..%v has length %v", prev, c, d)
		}
		prev = c
	}
	if 3600-prev > 120 {
		t.Fatalf("last chunk %v..3600 over max", prev)
	}
}

func TestCutOpenSilenceIgnored(t *testing.T) {
	sil := []Silence{{80, 81, false}, {115, 120, true}}
	if got := NextCut(120, sil, 60, 120); got != 80.5 {
		t.Fatalf("got %v, want 80.5", got)
	}
}

func TestDetectSilences(t *testing.T) {
	pcm := make([]float32, 3*SampleRate)
	sine := func(from, to float64) {
		for i := int(from * SampleRate); i < int(to*SampleRate); i++ {
			pcm[i] = float32(0.5 * math.Sin(2*math.Pi*440*float64(i)/SampleRate))
		}
	}
	sine(0, 1.0)
	sine(1.5, 2.0)
	sine(2.1, 2.5)
	want := []Silence{{1.0, 1.5, false}, {2.5, 3.0, true}}
	got := DetectSilences(pcm, -35, 0.3)
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if math.Abs(got[i].Start-want[i].Start) > 0.001 || math.Abs(got[i].End-want[i].End) > 0.001 || got[i].Open != want[i].Open {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestDetectSilencesNone(t *testing.T) {
	if got := DetectSilences(nil, -35, 0.3); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}
