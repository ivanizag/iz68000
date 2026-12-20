package iz68000

import "testing"

/*
mmuMemory refuses the accesses to a range of addresses, as the memory
management unit of the Lisa does with a segment that is not mapped, and the
writes to another, as with a read only one. It records the function code of
every access through the recordingMemory it extends.
*/
type mmuMemory struct {
	recordingMemory
	invalidFrom, invalidTo   uint32 // Refused, from and to included
	readOnlyFrom, readOnlyTo uint32
}

func (m *mmuMemory) ReadBus(fc FunctionCode, address uint32) (uint8, bool) {
	if address >= m.invalidFrom && address <= m.invalidTo {
		return 0, false
	}
	return m.recordingMemory.ReadBus(fc, address)
}

func (m *mmuMemory) WriteBus(fc FunctionCode, address uint32, value uint8) bool {
	if address >= m.invalidFrom && address <= m.invalidTo ||
		address >= m.readOnlyFrom && address <= m.readOnlyTo {
		return false
	}
	return m.recordingMemory.WriteBus(fc, address, value)
}

// The handlers of the exceptions used here, each one a few NOPs
const (
	handlerBusError     = 0x2000
	handlerAddressError = 0x2100
	handlerIllegal      = 0x2200
	handlerTrace        = 0x3000
	handlerTrap0        = 0x3100
	handlerLevel1       = 0x3200
)

// buildBusCPU returns a cpu with the program at $1000, the supervisor stack
// at $8000 and nothing refused yet
func buildBusCPU(program []uint16) (*State, *mmuMemory) {
	m := &mmuMemory{invalidFrom: 1, readOnlyFrom: 1} // Empty ranges
	return startBusCPU(m, m, program), m
}

// startBusCPU puts the vectors and the program in m, and starts a cpu on mem:
// m itself, or a memory that extends it
func startBusCPU(mem Memory, m *mmuMemory, program []uint16) *State {
	m.reset()
	s := NewM68000(mem)

	setLong(m, vectorResetSSP*4, 0x8000)
	setLong(m, vectorResetPC*4, 0x1000)
	for vector, handler := range map[int]uint32{
		vectorBusError:           handlerBusError,
		vectorAddressError:       handlerAddressError,
		vectorIllegalInstruction: handlerIllegal,
		vectorTrace:              handlerTrace,
		vectorTrap:               handlerTrap0,
		vectorAutovector:         handlerLevel1,
	} {
		setLong(m, uint32(vector)*4, handler)
		for i := uint32(0); i < 8; i += 2 {
			setWord(m, handler+i, 0x4e71) // NOP
		}
	}
	for i, word := range program {
		setWord(m, 0x1000+uint32(2*i), word)
	}

	s.Reset()
	return s
}

// groupZeroFrame is what a bus or an address error stacked
type groupZeroFrame struct {
	status  uint32
	address uint32
	ir      uint32
	sr      uint32
	pc      uint32
}

func readGroupZeroFrame(m Memory, sp uint32) groupZeroFrame {
	return groupZeroFrame{
		status:  uint32(getWord(m, sp)),
		address: getLong(m, sp+2),
		ir:      uint32(getWord(m, sp+6)),
		sr:      uint32(getWord(m, sp+8)),
		pc:      getLong(m, sp+10),
	}
}

func checkFrame(t *testing.T, got groupZeroFrame, want groupZeroFrame) {
	t.Helper()
	if got != want {
		t.Errorf("The frame is %+v, it should be %+v", got, want)
	}
}

func TestBusErrorOnARead(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x7001,                 // $1000 MOVEQ #1,D0
		0x3039, 0x0000, 0x4000, // $1002 MOVE.W ($4000).L,D0
	})
	m.invalidFrom, m.invalidTo = 0x4000, 0x4fff

	runSteps(s, 2)

	if s.lastExceptionVector != vectorBusError {
		t.Fatalf("The exception is %v, it should be the bus error", s.lastExceptionVector)
	}
	if s.reg.getPC() != handlerBusError {
		t.Errorf("The PC is $%06x, it should be on the handler", s.reg.getPC())
	}
	if s.reg.getD(0) != 1 {
		t.Errorf("D0 is $%08x, the read should not have reached it", s.reg.getD(0))
	}
	checkFrame(t, readGroupZeroFrame(m, s.reg.getSP()), groupZeroFrame{
		status:  0x3039&0xffe0 | statusRead | uint32(FunctionCodeSupervisorData),
		address: 0x4000,
		ir:      0x3039,
		sr:      0x2700,
		pc:      0x1008,
	})
}

// A long is two words: the first one is written when the second one fails,
// and the frame has the address of the second
func TestBusErrorOnTheSecondWordOfAWrite(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x23fc, 0x1122, 0x3344, 0x0000, 0x4ffe, // MOVE.L #$11223344,($4ffe).L
	})
	m.invalidFrom, m.invalidTo = 0x5000, 0x5fff

	runSteps(s, 1)

	if value := getWord(m, 0x4ffe); value != 0x1122 {
		t.Errorf("The first word is $%04x, it should have been written", value)
	}
	frame := readGroupZeroFrame(m, s.reg.getSP())
	if frame.address != 0x5000 {
		t.Errorf("The address on the frame is $%06x, it should be $5000", frame.address)
	}
	if frame.status&statusRead != 0 {
		t.Error("The frame should say that the access was a write")
	}
}

// The write of a result to a read only segment, after reading it
func TestBusErrorOnAReadOnlySegment(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x207c, 0x0000, 0x6000, // $1000 MOVEA.L #$6000,A0
		0x5250, // $1006 ADDQ.W #1,(A0)
	})
	setWord(m, 0x6000, 0x1234)
	m.readOnlyFrom, m.readOnlyTo = 0x6000, 0x6fff

	runSteps(s, 2)

	if s.lastExceptionVector != vectorBusError {
		t.Fatalf("The exception is %v, it should be the bus error", s.lastExceptionVector)
	}
	if value := getWord(m, 0x6000); value != 0x1234 {
		t.Errorf("The word is $%04x, it should not have changed", value)
	}
	frame := readGroupZeroFrame(m, s.reg.getSP())
	if frame.address != 0x6000 || frame.status&statusRead != 0 {
		t.Errorf("The frame is %+v, it should report a write to $6000", frame)
	}
	// The result is written after the prefetch of the next instruction
	if frame.pc != 0x100a {
		t.Errorf("The PC on the frame is $%06x, it should be $100a", frame.pc)
	}
}

/*
The stack probe that Lisa OS does on entering a procedure, TST.W -n(A7), on a
stack that has not grown that far yet. The handler extends the stack and
goes back to the probe, so the PC on the frame must be the real one: for a
displacement it does not count the extension word.
*/
func TestBusErrorOnAStackProbe(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x4a6f, 0xf000, // $1000 TST.W -$1000(A7)
	})
	m.invalidFrom, m.invalidTo = 0x6000, 0x70ff

	runSteps(s, 1)

	checkFrame(t, readGroupZeroFrame(m, s.reg.getSP()), groupZeroFrame{
		status:  0x4a6f&0xffe0 | statusRead | uint32(FunctionCodeSupervisorData),
		address: 0x7000,
		ir:      0x4a6f,
		sr:      0x2700,
		pc:      0x1002,
	})
}

/*
A jump into a segment that is not mapped fails as the processor prefetches
from the target, as part of the jump: before JSR pushes the return address,
and with the return address on the frame.
*/
func TestJumpIntoASegmentNotMapped(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x4eb9, 0x0000, 0x4000, // $1000 JSR ($4000).L
	})
	m.invalidFrom, m.invalidTo = 0x4000, 0x4fff

	runSteps(s, 1)

	if sp := s.reg.getSP(); sp != 0x8000-14 {
		t.Errorf("The SP is $%06x, only the frame should be on the stack", sp)
	}
	checkFrame(t, readGroupZeroFrame(m, s.reg.getSP()), groupZeroFrame{
		status:  0x4eb9&0xffe0 | statusRead | uint32(FunctionCodeSupervisorProgram),
		address: 0x4000,
		ir:      0x4eb9,
		sr:      0x2700,
		pc:      0x1006,
	})
}

func TestReturnIntoASegmentNotMapped(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x2f3c, 0x0000, 0x4000, // $1000 MOVE.L #$4000,-(A7)
		0x4e75, // $1006 RTS
	})
	m.invalidFrom, m.invalidTo = 0x4000, 0x4fff

	runSteps(s, 2)

	frame := readGroupZeroFrame(m, s.reg.getSP())
	if frame.address != 0x4000 || frame.pc != 0x1008 {
		t.Errorf("The frame is %+v, it should report $4000 and stack $1008", frame)
	}
	// RTS had pulled the return address
	if sp := s.reg.getSP(); sp != 0x8000-14 {
		t.Errorf("The SP is $%06x, it should be $%06x", sp, 0x8000-14)
	}
}

// A bus error while stacking the frame of a bus error is a double bus fault:
// the processor halts until it is reset
func TestDoubleBusFaultHalts(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x3039, 0x0000, 0x4000, // MOVE.W ($4000).L,D0
	})
	m.invalidFrom, m.invalidTo = 0x4000, 0x8fff // The stack too

	s.ExecuteInstruction()
	if !s.IsHalted() {
		t.Fatal("The processor should be halted")
	}

	pc, cycles := s.reg.getPC(), s.GetCycles()
	runSteps(s, 10)
	if s.reg.getPC() != pc || s.GetCycles() == cycles {
		t.Error("A halted processor should only let the time pass")
	}

	m.invalidTo = 0x4fff
	s.Reset()
	if s.IsHalted() || s.reg.getPC() != 0x1000 {
		t.Error("A reset should get the processor going again")
	}
}

// A bus error reading the vector of a trap is taken as a bus error, with the
// frame saying that no instruction was being executed
func TestBusErrorWhileTakingATrap(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x4e40, // TRAP #0
	})
	m.invalidFrom, m.invalidTo = vectorTrap*4, vectorTrap*4+3

	s.ExecuteInstruction()

	if s.IsHalted() {
		t.Fatal("The processor should not halt")
	}
	if s.reg.getPC() != handlerBusError {
		t.Errorf("The PC is $%06x, it should be on the handler of the bus error", s.reg.getPC())
	}
	frame := readGroupZeroFrame(m, s.reg.getSP())
	if frame.status&statusNotInstruction == 0 {
		t.Errorf("The status word is $%04x, it should have the I/N bit set", frame.status)
	}
	if frame.address != vectorTrap*4 || FunctionCode(frame.status&7) != FunctionCodeSupervisorData {
		t.Errorf("The frame is %+v, it should report the read of the vector", frame)
	}
}

func TestBusErrorOnTheResetVectorsHalts(t *testing.T) {
	s, m := buildBusCPU(nil)
	m.invalidFrom, m.invalidTo = 0, 7
	s.Reset()
	if !s.IsHalted() {
		t.Error("The processor should be halted")
	}
}

func TestFunctionCodes(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x207c, 0x0000, 0x6000, // $1000 MOVEA.L #$6000,A0
		0x3010,         // $1006 MOVE.W (A0),D0
		0x303a, 0x0100, // $1008 MOVE.W ($100,PC),D0, from $110a
		0x027c, 0xdfff, // $100c ANDI.W #$dfff,SR, to user mode
		0x3010,         // $1010 MOVE.W (A0),D0
		0x303a, 0x0100, // $1012 MOVE.W ($100,PC),D0, from $1114
	})

	cases := []struct {
		read FunctionCode
		at   uint32
	}{
		{FunctionCodeSupervisorData, 0x6000},
		{FunctionCodeSupervisorProgram, 0x110a},
		{FunctionCodeUserData, 0x6000},
		{FunctionCodeUserProgram, 0x1114},
	}

	s.ExecuteInstruction()
	for i, c := range cases {
		if i == 2 {
			s.ExecuteInstruction() // The ANDI
		}
		m.accesses = m.accesses[:0]
		s.ExecuteInstruction()

		program := FunctionCodeSupervisorProgram
		if !c.read.IsSupervisor() {
			program = FunctionCodeUserProgram
		}
		for _, a := range m.accesses {
			want := program
			if a.address&^1 == c.at {
				want = c.read
			}
			if a.fc != want {
				t.Errorf("Case %v: the access to $%06x has the function code %v, it should be %v",
					i, a.address, a.fc, want)
			}
		}
	}
}

func TestTheResetVectorsAreReadFromTheProgramSpace(t *testing.T) {
	s, m := buildBusCPU(nil)
	m.accesses = m.accesses[:0]
	s.Reset()
	if len(m.accesses) != 8 {
		t.Fatalf("The reset made %v accesses, it should be 8", len(m.accesses))
	}
	for _, a := range m.accesses {
		if a.fc != FunctionCodeSupervisorProgram || a.write {
			t.Errorf("The access to $%06x has the function code %v, it should be a read of %v",
				a.address, a.fc, FunctionCodeSupervisorProgram)
		}
	}
}

// The exception frames are written to the supervisor data space, even when
// the exception comes from user mode
func TestTheFramesGoToTheSupervisorDataSpace(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x027c, 0xdfff, // ANDI.W #$dfff,SR, to user mode
		0x4e40, // TRAP #0
	})
	s.ExecuteInstruction()
	m.accesses = m.accesses[:0]
	s.ExecuteInstruction()

	for _, a := range m.accesses {
		if a.write && a.fc != FunctionCodeSupervisorData {
			t.Errorf("The write to $%06x has the function code %v, it should be %v",
				a.address, a.fc, FunctionCodeSupervisorData)
		}
	}
}

/*
The processor fetches the first word of the handler as part of the exception
processing. A vector with an odd address fails there with an address error: a
double bus fault while taking a bus or an address error, which is how the Lisa
Office System restarts the machine.
*/
func TestOddVectorOfAnAddressErrorHalts(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x31c0, 0x2001, // MOVE.W D0,($2001).W
	})
	setLong(m, vectorAddressError*4, 0xffffffff)

	cycles := s.GetCycles()
	s.ExecuteInstruction()
	if !s.IsHalted() {
		t.Fatalf("The processor should be halted, the PC is $%06x", s.reg.getPC())
	}
	if s.GetCycles() <= cycles {
		t.Error("The time should go on")
	}
}

// Taking any other exception, the address error is taken instead, marked as not
// happening on an instruction. With or without a Bus.
func TestOddVectorOfATrapIsAnAddressError(t *testing.T) {
	onBus, mOnBus := buildBusCPU([]uint16{
		0x4e40, // TRAP #0
	})
	plain, mPlain := buildTestCPU([]uint16{
		0x4e40, // TRAP #0
	})
	setLong(mPlain, vectorAddressError*4, handlerAddressError)

	for _, c := range []struct {
		s *State
		m Memory
	}{{onBus, mOnBus}, {plain, mPlain}} {
		setLong(c.m, vectorTrap*4, 0x3001)
		c.s.ExecuteInstruction()

		if c.s.IsHalted() {
			t.Fatal("The processor should not halt")
		}
		if c.s.reg.getPC() != handlerAddressError {
			t.Errorf("The PC is $%06x, it should be on the handler of the address error", c.s.reg.getPC())
		}
		frame := readGroupZeroFrame(c.m, c.s.reg.getSP())
		if frame.status&statusNotInstruction == 0 {
			t.Errorf("The status word is $%04x, it should have the I/N bit set", frame.status)
		}
		if frame.address != 0x3001 || FunctionCode(frame.status&7) != FunctionCodeSupervisorProgram {
			t.Errorf("The frame is %+v, it should report the fetch from $3001", frame)
		}
	}
}

func TestOddResetVectorHalts(t *testing.T) {
	s, m := buildBusCPU(nil)
	setLong(m, vectorResetPC*4, 0x1001)
	s.Reset()
	if !s.IsHalted() {
		t.Errorf("The processor should be halted, the PC is $%06x", s.reg.getPC())
	}
}
