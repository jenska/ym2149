package ym2149

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// Save states. Chip and ClockDomain implement encoding.BinaryMarshaler and
// encoding.BinaryUnmarshaler, so a host can save them directly, through
// encoding/gob, or as devices of an emulator that collects
// BinaryMarshaler state (such as m68kemu's CPU.SaveState).
//
// A chip's state is everything that decides its output from the current
// cycle on: the registers and the selected register, the cycle counter, the
// port input latches, the tone, noise and envelope generators with their
// counters, the phase of the PCM resampler and the timed writes that are
// still pending. Restoring it and stepping produces exactly the samples the
// saved chip would have produced.
//
// Not saved: the configuration and the PCM already queued for the host. The
// mono and per-channel sample buffers are left as they are by
// UnmarshalBinary; drain or discard them as the host's audio path needs.
//
// UnmarshalBinary needs a chip with the same ClockHz and OutputSampleRate as
// the saved one and returns ErrStateMismatch otherwise. It decodes and checks
// the whole state before it changes anything, so on an error the chip is left
// as it was.

var (
	// ErrStateMismatch reports a save state made by a chip or clock domain
	// with different clock rates.
	ErrStateMismatch = errors.New("ym2149: the save state does not fit this chip")
	// ErrStateCorrupt reports a save state that is malformed, truncated or
	// written by an unknown version.
	ErrStateCorrupt = errors.New("ym2149: corrupt save state")
)

const (
	chipStateMagic        = "YM2149ST"
	clockDomainStateMagic = "YM2149CD"
	stateVersion          = 1
)

// Flag bits of the chip state.
const (
	stateFlagToneA = 1 << iota
	stateFlagToneB
	stateFlagToneC
	stateFlagNoise
	stateFlagEnvHolding
	stateFlagsMask = 1<<iota - 1
)

type chipState struct {
	registers    [16]byte
	selected     byte
	cycles       uint64
	portAInput   byte
	portBInput   byte
	dividerPhase byte
	toneCounters [3]uint16
	toneOutputs  [3]bool
	noiseCounter byte
	noiseOutput  bool
	noiseLFSR    uint32
	envCounter   uint16
	envStep      byte
	envAttack    byte
	envHolding   bool
	samplePhase  uint64
	sampleAccum  float64
	channelAccum [3]float64
	pending      []timedWrite
}

// MarshalBinary returns the chip's save state.
func (c *Chip) MarshalBinary() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var flags byte
	for ch := range 3 {
		if c.toneOutputs[ch] {
			flags |= stateFlagToneA << ch
		}
	}
	if c.noiseOutput {
		flags |= stateFlagNoise
	}
	if c.envHolding {
		flags |= stateFlagEnvHolding
	}

	b := make([]byte, 0, 128+len(c.pending)*10)
	b = append(b, chipStateMagic...)
	b = append(b, stateVersion)
	b = binary.LittleEndian.AppendUint32(b, uint32(c.cfg.ClockHz))
	b = binary.LittleEndian.AppendUint32(b, uint32(c.cfg.OutputSampleRate))
	b = append(b, c.registers[:]...)
	b = append(b, c.selected)
	b = binary.LittleEndian.AppendUint64(b, c.cycles)
	b = append(b, c.ports.AInput, c.ports.BInput, c.internalDividerPhase, flags)
	for _, v := range c.toneCounters {
		b = binary.LittleEndian.AppendUint16(b, v)
	}
	b = append(b, c.noiseCounter)
	b = binary.LittleEndian.AppendUint32(b, c.noiseLFSR)
	b = binary.LittleEndian.AppendUint16(b, c.envCounter)
	b = append(b, byte(c.envStep), byte(c.envAttack))
	b = binary.LittleEndian.AppendUint64(b, c.samplePhase)
	b = binary.LittleEndian.AppendUint64(b, math.Float64bits(c.sampleAccum))
	for _, v := range c.channelAccum {
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(v))
	}
	b = binary.LittleEndian.AppendUint32(b, uint32(len(c.pending)))
	for _, w := range c.pending {
		b = binary.LittleEndian.AppendUint64(b, w.at)
		b = append(b, w.reg, w.value)
	}
	return b, nil
}

// UnmarshalBinary restores a save state written by MarshalBinary.
func (c *Chip) UnmarshalBinary(data []byte) error {
	r := stateReader{data: data}
	if err := r.header(chipStateMagic); err != nil {
		return err
	}
	clockHz, sampleRate := r.u32(), r.u32()
	if r.err == nil && (int(clockHz) != c.cfg.ClockHz || int(sampleRate) != c.cfg.OutputSampleRate) {
		return fmt.Errorf("%w: saved at %d Hz with %d Hz output, the chip runs at %d Hz with %d Hz output",
			ErrStateMismatch, clockHz, sampleRate, c.cfg.ClockHz, c.cfg.OutputSampleRate)
	}

	var s chipState
	copy(s.registers[:], r.bytes(16))
	s.selected = r.u8()
	s.cycles = r.u64()
	s.portAInput, s.portBInput, s.dividerPhase = r.u8(), r.u8(), r.u8()
	flags := r.u8()
	for ch := range s.toneCounters {
		s.toneCounters[ch] = r.u16()
		s.toneOutputs[ch] = flags&(stateFlagToneA<<ch) != 0
	}
	s.noiseOutput = flags&stateFlagNoise != 0
	s.envHolding = flags&stateFlagEnvHolding != 0
	s.noiseCounter = r.u8()
	s.noiseLFSR = r.u32()
	s.envCounter = r.u16()
	s.envStep, s.envAttack = r.u8(), r.u8()
	s.samplePhase = r.u64()
	s.sampleAccum = r.f64()
	for ch := range s.channelAccum {
		s.channelAccum[ch] = r.f64()
	}
	n := r.u32()
	if r.err == nil && uint64(n)*10 > uint64(len(r.data)-r.off) {
		r.fail("%d pending writes in %d bytes", n, len(r.data)-r.off)
	}
	if r.err == nil && n > 0 {
		s.pending = make([]timedWrite, n)
		for i := range s.pending {
			s.pending[i] = timedWrite{at: r.u64(), reg: r.u8(), value: r.u8()}
		}
	}
	if err := r.end(); err != nil {
		return err
	}

	switch {
	case s.selected > 0x0f:
		return corrupt("selected register %d", s.selected)
	case s.dividerPhase >= internalDivider:
		return corrupt("divider phase %d", s.dividerPhase)
	case flags&^stateFlagsMask != 0:
		return corrupt("flags %#02x", flags)
	case s.noiseLFSR > 0x1ffff:
		return corrupt("noise LFSR %#x", s.noiseLFSR)
	case s.envStep >= envelopeSteps:
		return corrupt("envelope step %d", s.envStep)
	case s.envAttack != 0 && s.envAttack != envelopeSteps-1:
		return corrupt("envelope attack %d", s.envAttack)
	case s.samplePhase >= uint64(c.cfg.ClockHz):
		return corrupt("sample phase %d", s.samplePhase)
	case !finite(s.sampleAccum) || !finite(s.channelAccum[0]) || !finite(s.channelAccum[1]) || !finite(s.channelAccum[2]):
		return corrupt("sample accumulator is not finite")
	}
	for i, w := range s.pending {
		if w.reg > 0x0f {
			return corrupt("pending write to register %d", w.reg)
		}
		if i > 0 && w.at < s.pending[i-1].at {
			return corrupt("pending writes out of order")
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.applyStateLocked(&s)
	return nil
}

func (c *Chip) applyStateLocked(s *chipState) {
	c.registers = s.registers
	c.selected = s.selected
	c.cycles = s.cycles
	c.ports.AInput, c.ports.BInput = s.portAInput, s.portBInput
	c.updatePortsLocked()
	c.internalDividerPhase = s.dividerPhase
	c.toneCounters = s.toneCounters
	c.toneOutputs = s.toneOutputs
	c.noiseCounter = s.noiseCounter
	c.noiseOutput = s.noiseOutput
	c.noiseLFSR = s.noiseLFSR
	_, c.envHold, c.envAlternate = envelopeShape(c.registers[13] & 0x0f)
	c.envCounter = s.envCounter
	c.envStep = int(s.envStep)
	c.envAttack = int(s.envAttack)
	c.envVolume = c.envStep ^ c.envAttack
	c.envHolding = s.envHolding
	c.samplePhase = s.samplePhase
	c.sampleAccum = s.sampleAccum
	if c.channelTaps {
		c.channelAccum = s.channelAccum
	} else {
		c.channelAccum = [3]float64{}
	}
	c.pending = append(c.pending[:0], s.pending...)
}

// MarshalBinary returns the clock domain's save state: its rates and the
// fractional remainder carried into the next Advance.
func (d *ClockDomain) MarshalBinary() ([]byte, error) {
	b := make([]byte, 0, len(clockDomainStateMagic)+1+24)
	b = append(b, clockDomainStateMagic...)
	b = append(b, stateVersion)
	b = binary.LittleEndian.AppendUint64(b, d.sourceHz)
	b = binary.LittleEndian.AppendUint64(b, d.targetHz)
	b = binary.LittleEndian.AppendUint64(b, d.remainder)
	return b, nil
}

// UnmarshalBinary restores a save state written by MarshalBinary. The clock
// domain must convert between the same rates as the saved one.
func (d *ClockDomain) UnmarshalBinary(data []byte) error {
	r := stateReader{data: data}
	if err := r.header(clockDomainStateMagic); err != nil {
		return err
	}
	sourceHz, targetHz, remainder := r.u64(), r.u64(), r.u64()
	if err := r.end(); err != nil {
		return err
	}
	if sourceHz != d.sourceHz || targetHz != d.targetHz {
		return fmt.Errorf("%w: saved for %d Hz to %d Hz, the clock domain converts %d Hz to %d Hz",
			ErrStateMismatch, sourceHz, targetHz, d.sourceHz, d.targetHz)
	}
	if remainder >= d.sourceHz {
		return corrupt("clock domain remainder %d", remainder)
	}
	d.remainder = remainder
	return nil
}

// stateReader decodes a save state. The first error sticks; later reads
// return zero values.
type stateReader struct {
	data []byte
	off  int
	err  error
}

func (r *stateReader) fail(format string, args ...any) {
	if r.err == nil {
		r.err = corrupt(format, args...)
	}
}

func (r *stateReader) bytes(n int) []byte {
	if r.err != nil {
		return nil
	}
	if len(r.data)-r.off < n {
		r.fail("truncated after %d bytes", len(r.data))
		return nil
	}
	b := r.data[r.off : r.off+n]
	r.off += n
	return b
}

func (r *stateReader) u8() byte {
	if b := r.bytes(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *stateReader) u16() uint16 {
	if b := r.bytes(2); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

func (r *stateReader) u32() uint32 {
	if b := r.bytes(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

func (r *stateReader) u64() uint64 {
	if b := r.bytes(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

func (r *stateReader) f64() float64 { return math.Float64frombits(r.u64()) }

func (r *stateReader) header(magic string) error {
	if string(r.bytes(len(magic))) != magic {
		r.err = nil
		return corrupt("not a %s save state", magic)
	}
	if v := r.u8(); r.err == nil && v != stateVersion {
		return corrupt("unsupported version %d", v)
	}
	return r.err
}

func (r *stateReader) end() error {
	if r.err == nil && r.off != len(r.data) {
		r.fail("%d trailing bytes", len(r.data)-r.off)
	}
	return r.err
}

func corrupt(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrStateCorrupt, fmt.Sprintf(format, args...))
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
