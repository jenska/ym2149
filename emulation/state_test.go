package ym2149

import (
	"bytes"
	"encoding/gob"
	"errors"
	"slices"
	"testing"
)

// busyChip returns a chip in the middle of a tune: three tones, noise, a
// running envelope, port A as output, timed writes still pending and a
// resampler phase that is not on a sample boundary.
func busyChip(t *testing.T, taps bool) *Chip {
	t.Helper()
	c := New(Config{ChannelTaps: taps})
	for _, w := range [][2]byte{
		{0, 0x1d}, {1, 0x01}, {2, 0x77}, {3, 0x00}, {4, 0x33}, {5, 0x02},
		{6, 0x05}, {7, 0b01_110_000}, {8, 0x0f}, {9, 0x10}, {10, 0x1a},
		{11, 0x0b}, {12, 0x00}, {13, 0x0e}, {14, 0xa5},
	} {
		c.Write(w[0], w[1])
	}
	c.SetPortBInput(0x5a)
	c.Step(12_345)
	c.WriteAt(c.Cycles()+500, 8, 0x08)
	c.WriteAt(c.Cycles()+9_000, 13, 0x0a)
	c.WriteAt(c.Cycles()+9_000, 6, 0x1f)
	c.SelectRegister(15)
	drainAll(c)
	return c
}

func drainAll(c *Chip) (mono []float32, channels [3][]float32) {
	mono = make([]float32, c.BufferedSamples())
	mono = mono[:c.DrainMonoF32(mono)]
	for ch := range channels {
		channels[ch] = make([]float32, c.BufferedChannelSamples())
		channels[ch] = channels[ch][:c.DrainChannelF32(ch, channels[ch])]
	}
	return mono, channels
}

func mustMarshal(t *testing.T, c *Chip) []byte {
	t.Helper()
	data, err := c.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	return data
}

func TestStateRoundTripReproducesOutput(t *testing.T) {
	for _, taps := range []bool{false, true} {
		orig := busyChip(t, taps)
		data := mustMarshal(t, orig)

		restored := New(Config{ChannelTaps: taps})
		restored.Write(3, 0xff) // state that the load must replace
		restored.Step(77)
		if err := restored.UnmarshalBinary(data); err != nil {
			t.Fatalf("taps=%v: UnmarshalBinary: %v", taps, err)
		}
		drainAll(restored) // PCM queued before the load is not part of the state
		if !bytes.Equal(mustMarshal(t, restored), data) {
			t.Fatalf("taps=%v: restored chip saves a different state", taps)
		}
		if restored.Ports() != orig.Ports() || restored.ReadData() != orig.ReadData() || restored.PendingWrites() != 3 {
			t.Fatalf("taps=%v: ports, selected register or pending writes differ", taps)
		}

		for range 4 {
			orig.Step(3_001)
			restored.Step(3_001)
			wantMono, wantCh := drainAll(orig)
			gotMono, gotCh := drainAll(restored)
			if len(wantMono) == 0 || !slices.Equal(gotMono, wantMono) {
				t.Fatalf("taps=%v: mono output differs after restore (%d vs %d samples)", taps, len(gotMono), len(wantMono))
			}
			for ch := range 3 {
				if !slices.Equal(gotCh[ch], wantCh[ch]) {
					t.Fatalf("taps=%v: channel %d output differs after restore", taps, ch)
				}
			}
		}
		if orig.Cycles() != restored.Cycles() {
			t.Fatalf("taps=%v: cycles %d vs %d", taps, restored.Cycles(), orig.Cycles())
		}
	}
}

func TestStateLeavesQueuedSamplesAlone(t *testing.T) {
	c := New(Config{})
	data := mustMarshal(t, busyChip(t, false))
	c.Step(10_000)
	queued := c.BufferedSamples()
	if err := c.UnmarshalBinary(data); err != nil {
		t.Fatal(err)
	}
	if c.BufferedSamples() != queued {
		t.Fatalf("queued samples %d, want %d", c.BufferedSamples(), queued)
	}
}

func TestStateWithGob(t *testing.T) {
	orig := busyChip(t, false)
	domain := NewPSGClockDomain(8_000_000, 2_000_000)
	domain.Advance(7)

	var buf bytes.Buffer
	enc := gob.NewEncoder(&buf)
	if err := enc.Encode(orig); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(domain); err != nil {
		t.Fatal(err)
	}

	restored := New(Config{})
	restoredDomain := NewPSGClockDomain(8_000_000, 2_000_000)
	dec := gob.NewDecoder(&buf)
	if err := dec.Decode(restored); err != nil {
		t.Fatal(err)
	}
	if err := dec.Decode(restoredDomain); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustMarshal(t, restored), mustMarshal(t, orig)) {
		t.Fatal("gob round trip changed the chip state")
	}
	if restoredDomain.Remainder() != domain.Remainder() || restoredDomain.Advance(5) != domain.Advance(5) {
		t.Fatal("gob round trip changed the clock domain")
	}
}

func TestStateRejectsOtherConfiguration(t *testing.T) {
	data := mustMarshal(t, busyChip(t, false))
	for _, cfg := range []Config{{OutputSampleRate: 44_100}, {ClockHz: 1_000_000}} {
		c := New(cfg)
		before := mustMarshal(t, c)
		if err := c.UnmarshalBinary(data); !errors.Is(err, ErrStateMismatch) {
			t.Fatalf("%+v: err = %v, want ErrStateMismatch", cfg, err)
		}
		if !bytes.Equal(mustMarshal(t, c), before) {
			t.Fatalf("%+v: a refused load changed the chip", cfg)
		}
	}
}

func TestStateRejectsCorruptData(t *testing.T) {
	good := mustMarshal(t, busyChip(t, false))
	c := New(Config{})
	c.Write(0, 0x42)
	before := mustMarshal(t, c)

	check := func(name string, data []byte) {
		t.Helper()
		if err := c.UnmarshalBinary(data); !errors.Is(err, ErrStateCorrupt) {
			t.Fatalf("%s: err = %v, want ErrStateCorrupt", name, err)
		}
		if !bytes.Equal(mustMarshal(t, c), before) {
			t.Fatalf("%s: a refused load changed the chip", name)
		}
	}
	patch := func(off int, v byte) []byte {
		data := slices.Clone(good)
		data[off] = v
		return data
	}

	for n := range len(good) {
		check("truncated", good[:n])
	}
	check("trailing byte", append(slices.Clone(good), 0))
	check("magic", patch(0, 'X'))
	check("version", patch(8, 2))
	const regs = 8 + 1 + 4 + 4
	check("selected register", patch(regs+16, 0x10))
	check("divider phase", patch(regs+16+1+8+2, internalDivider))
	check("flags", patch(regs+16+1+8+3, 0x20))
	const env = regs + 16 + 1 + 8 + 4 + 6 + 1 + 4 + 2
	check("envelope step", patch(env, envelopeSteps))
	check("envelope attack", patch(env+1, 7))
	check("clock domain state", mustMarshalDomain(t, NewClockDomain(1, 1)))
}

func mustMarshalDomain(t *testing.T, d *ClockDomain) []byte {
	t.Helper()
	data, err := d.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestClockDomainState(t *testing.T) {
	d := NewPSGClockDomain(8_000_000, 2_000_000)
	d.Advance(3)
	data := mustMarshalDomain(t, d)

	restored := NewPSGClockDomain(8_000_000, 2_000_000)
	if err := restored.UnmarshalBinary(data); err != nil {
		t.Fatal(err)
	}
	if restored.Remainder() != d.Remainder() {
		t.Fatalf("remainder %d, want %d", restored.Remainder(), d.Remainder())
	}

	other := NewPSGClockDomain(16_000_000, 2_000_000)
	if err := other.UnmarshalBinary(data); !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("err = %v, want ErrStateMismatch", err)
	}
	if err := restored.UnmarshalBinary(data[:len(data)-1]); !errors.Is(err, ErrStateCorrupt) {
		t.Fatalf("err = %v, want ErrStateCorrupt", err)
	}
}
