package iz68000

import (
	"encoding/binary"
	"fmt"
	"io"
)

// https://www.nxp.com/docs/en/reference-manual/M68000PRM.pdf
// https://www.nxp.com/files-static/archives/doc/ref_manual/M68000UM.pdf
// http://goldencrystal.free.fr/M68kOpcodes-v2.3.pdf
// https://github.com/TomHarte/ProcessorTests

// State represents the state of the simulated device
type State struct {
	opcodes *[65536]opcode
	trace   bool

	reg    registers
	mem    Memory
	cycles uint64

	irqLevel     uint8
	lastIrqLevel uint8
	stopped      bool // Waiting for an interrupt after a STOP instruction

	ir            uint16 // The opcode word being executed
	instructionPC uint32 // Where that opcode word was read from
	extraCycles   int    // Cycles added by the instruction to the ones on the table

	// The vector of the exception raised by the last instruction executed,
	// or 0 if it completed
	lastExceptionVector int

	// True when that exception was an address error that aborted the
	// instruction, whose cycle count is then only an approximation
	lastExceptionAborted bool

	// The cycle count before the current instruction, to charge an aborted
	// one with only the part of it that ran
	instructionStartCycles uint64

	lastResolvedAddress uint32

	// memory is the Memory given, for the tools that look at it from
	// outside, mem where the processor accesses it, and bus the Bus that
	// memory implements, or nil: see busMemory
	memory  Memory
	bus     Bus
	wordBus WordBus

	// program is set while the processor reads from the program space, see
	// FunctionCode
	program bool

	// halted is the processor stopped by a double bus fault, until a reset
	halted bool

	// tracePending is the trace exception to take before the next
	// instruction. It is set as an instruction starts with the T bit on, as
	// the one that sets it is not traced and the one that clears it is.
	tracePending bool

	// fault is how far the current instruction has got, for the frame of a
	// bus or an address error
	fault faultState

	// raising is set as an exception is raised, so that the instructions
	// that complete, nearly all of them, do not pay for a recover(): see
	// recoverException
	raising bool
}

type opcode struct {
	name     string
	size     int
	operands int
	cycles   int
	eaCycles int // The part of cycles spent calculating the effective address
	action   opFunc
}

type opFunc func(s *State, ir uint16, op *opcode)

/*
ExecuteInstruction transforms the state given after a single instruction is
executed. An instruction aborted by an exception counts as executed.

The exceptions due between two instructions are taken first: the trace of the
instruction before, and then an interrupt. A halted processor does nothing.
*/
func (s *State) ExecuteInstruction() {
	if s.halted {
		s.cycles += 4
		return
	}

	if s.stopped && !s.tracePending && s.pendingInterrupt() == 0 {
		// Still waiting after a STOP, as most of an idle machine's
		// instructions are: what the path below does then, without the
		// deferred recover that nothing here can need
		s.lastIrqLevel = s.irqLevel
		s.lastExceptionVector = 0
		s.lastExceptionAborted = false
		s.extraCycles = 0
		s.cycles += 4
		return
	}

	defer s.recoverException()

	if s.tracePending {
		s.takeTrace()
		if s.halted {
			return
		}
	}

	if level := s.pendingInterrupt(); level != 0 {
		s.processInterrupt(level)
	}
	s.lastIrqLevel = s.irqLevel
	s.lastExceptionVector = 0
	s.lastExceptionAborted = false
	s.extraCycles = 0

	if s.stopped || s.halted {
		// The STOP instruction waits for an interrupt to resume
		s.cycles += 4
		return
	}
	s.tracePending = s.reg.sr&flagT != 0
	s.fault = faultState{}

	var traceLine string
	if s.trace {
		line, _ := s.DisasmInstruction(s.reg.getPC())
		traceLine = fmt.Sprintf("%-40s", line)
	}

	// The base time is counted before the fetch, so that an instruction
	// aborted by an exception, the fetch included, can be charged for only
	// part of it
	s.instructionStartCycles = s.cycles
	s.instructionPC = s.reg.getPC()
	s.ir = s.fetchWord()
	op := &s.opcodes[s.ir]
	if op.action == nil {
		// A word that decodes to nothing on the 68000 is an illegal
		// instruction, not a reason to stop. The bit patterns taken by
		// the later processors land here, and software uses that on
		// purpose: the Macintosh ROM finds out which processor it is
		// running on by executing a MOVEC, $4e7b, and catching this.
		s.raiseException(vectorIllegalInstruction)
	}

	s.cycles += uint64(op.cycles)
	op.action(s, s.ir, op)
	s.cycles += uint64(s.extraCycles)

	if s.trace {
		fmt.Printf("%s %v\n", traceLine, s.reg)
	}
}

// takeTrace takes the trace of the last instruction, before the interrupts as
// the processor does. STOP is left behind.
func (s *State) takeTrace() {
	s.tracePending = false
	s.stopped = false
	s.takeException(exceptionSignal{vector: vectorTrace})
	s.cycles += uint64(exceptionCycles(vectorTrace))
}

// recoverException catches the instructions aborted by an exception. It is
// deferred by ExecuteInstruction(), the only place where recover() can work.
func (s *State) recoverException() {
	if !s.raising {
		// Nothing was raised: any other panic goes on its way, as it
		// would after a recover() and a panic again
		return
	}
	s.raising = false
	r := recover()
	if r == nil {
		return
	}

	e, ok := r.(exceptionSignal)
	if !ok {
		panic(r)
	}
	s.program = false
	s.chargeExceptionCycles(e)
	s.takeException(e)

	// The instructions that trap are still traced, with the handler of the
	// trap on the frame. The ones that could not be executed, and those
	// aborted by a bus or address error, are not.
	s.tracePending = s.tracePending && !s.halted && isTrap(e.vector)
}

// isTrap tells the exceptions raised by an instruction that did execute
func isTrap(vector int) bool {
	switch vector {
	case vectorZeroDivide, vectorChk, vectorTrapv:
		return true
	}
	return vector >= vectorTrap && vector < vectorTrap+16
}

/*
Reset resets the processor. The supervisor stack pointer and the program
counter are loaded from the two first vectors, read from the supervisor
program space. A bus error reading them halts the processor.
*/
func (s *State) Reset() {
	s.reg.sr = flagS | flagI // Supervisor mode with the interrupts masked
	s.reg.otherSP = 0
	s.stopped = false
	s.halted = false
	s.tracePending = false
	s.cycles += 40

	defer func() {
		s.program = false
		r := recover()
		if r == nil {
			return
		}
		if _, ok := r.(exceptionSignal); !ok {
			panic(r)
		}
		s.halt()
	}()
	s.program = true
	s.reg.setSP(s.peekLong(vectorResetSSP * 4))
	pc := s.peekLong(vectorResetPC * 4)
	if pc&1 != 0 {
		// The prefetch that ends the reset fails on an odd address
		s.halt()
		return
	}
	s.reg.setPC(pc)
}

// IsHalted tells if the processor stopped on a double bus fault: a bus error
// while stacking the frame of a bus or an address error, or while reading the
// reset vectors. It stays halted until Reset().
func (s *State) IsHalted() bool {
	return s.halted
}

/*
Memory access. Note that word and long accesses to an odd address raise an
address error, aborting the instruction. Bytes can be read anywhere.

With a Bus, a byte that can't be accessed raises a bus error, see busMemory.
*/

// functionCode is the function code of the access being made now
func (s *State) functionCode() FunctionCode {
	fc := FunctionCode(functionCodeData)
	if s.program {
		fc = functionCodeProgram
	}
	if s.reg.isSupervisor() {
		fc |= functionCodeSupervisor
	}
	return fc
}

/*
busMemory puts a Bus where the processor reads and writes a Memory, so that
the accesses of the processor are the same with a Bus or without: those of an
emulator that has none, most of its time, stay as short as they were. An
access that fails raises the bus error from here, with the address of the
byte: the one of the word, but on a word that only fails on its second byte.
*/
type busMemory struct {
	s   *State
	bus Bus
}

func (b *busMemory) Peek(address uint32) uint8 {
	value, ok := b.bus.ReadBus(b.s.functionCode(), address)
	if !ok {
		b.s.raiseBusError(address, false)
	}
	return value
}

func (b *busMemory) PeekCode(address uint32) uint8 {
	return b.Peek(address)
}

func (b *busMemory) Poke(address uint32, value uint8) {
	if !b.bus.WriteBus(b.s.functionCode(), address, value) {
		b.s.raiseBusError(address, true)
	}
}

func (s *State) peekByte(address uint32) uint32 {
	return uint32(s.mem.Peek(address & addressMask))
}

func (s *State) peekWord(address uint32) uint32 {
	if address&1 != 0 {
		s.raiseAddressError(address, false)
	}
	if s.wordBus != nil {
		if value, ok := s.wordBus.ReadBusWord(s.functionCode(), address&addressMask); ok {
			return uint32(value)
		}
	}
	return s.peekByte(address)<<8 | s.peekByte(address+1)
}

func (s *State) peekLong(address uint32) uint32 {
	return s.peekWord(address)<<16 | s.peekWord(address+2)
}

func (s *State) pokeByte(address uint32, value uint32) {
	s.mem.Poke(address&addressMask, uint8(value))
}

func (s *State) pokeWord(address uint32, value uint32) {
	if address&1 != 0 {
		s.raiseAddressError(address, true)
	}
	if s.wordBus != nil && s.wordBus.WriteBusWord(s.functionCode(), address&addressMask, uint16(value)) {
		return
	}
	s.pokeByte(address, value>>8)
	s.pokeByte(address+1, value)
}

func (s *State) pokeLong(address uint32, value uint32) {
	s.pokeWord(address, value>>16)
	s.pokeWord(address+2, value)
}

// peekSizedReversed reads the low word of a long first, the order that ADDX
// and SUBX use on their predecrement operands. It only shows on the address
// reported by an address error.
func (s *State) pokeSizedReversed(address uint32, size int, value uint32) {
	if size != sizeLong {
		s.pokeSized(address, size, value)
		return
	}
	s.pokeWord(address+2, value)
	s.pokeWord(address, value>>16)
}

func (s *State) peekSizedReversed(address uint32, size int) uint32 {
	if size != sizeLong {
		return s.peekSized(address, size)
	}
	low := s.peekWord(address + 2)
	return s.peekWord(address)<<16 | low
}

func (s *State) peekSized(address uint32, size int) uint32 {
	switch size {
	case sizeByte:
		return s.peekByte(address)
	case sizeWord:
		return s.peekWord(address)
	}
	return s.peekLong(address)
}

func (s *State) pokeSized(address uint32, size int, value uint32) {
	switch size {
	case sizeByte:
		s.pokeByte(address, value)
	case sizeWord:
		s.pokeWord(address, value)
	default:
		s.pokeLong(address, value)
	}
}

// pokeWordRaw writes without checking the alignment. Used to build the
// exception frames, a misaligned stack there would be a double bus fault.
func (s *State) pokeWordRaw(address uint32, value uint32) {
	s.pokeByte(address, value>>8)
	s.pokeByte(address+1, value)
}

func (s *State) pokeLongRaw(address uint32, value uint32) {
	s.pokeWordRaw(address, value>>16)
	s.pokeWordRaw(address+2, value)
}

// fetchWord reads the next word of the instruction stream
func (s *State) fetchWord() uint16 {
	pc := s.reg.getPC()
	if s.bus == nil {
		value := s.peekWord(pc)
		s.reg.setPC(pc + 2)
		return uint16(value)
	}
	s.program = true
	value := s.peekWord(pc)
	s.program = false
	s.reg.setPC(pc + 2)
	return uint16(value)
}

// peekProgram reads an operand from the program space, the one of the
// addressing modes relative to the PC
func (s *State) peekProgram(address uint32, size int) uint32 {
	s.program = true
	value := s.peekSized(address, size)
	s.program = false
	return value
}

func (s *State) fetchLong() uint32 {
	return uint32(s.fetchWord())<<16 | uint32(s.fetchWord())
}

/*
checkJumpTarget does the prefetch from the target of a jump, which the
processor does as part of the jump. An odd target raises the address error
here and not on the next fetch, and with a Bus so does a target that can't be
read: a jump into a segment that is not mapped. The instructions that push a
return address or write back a counter check it before committing anything.

faultPC is what the frame of either error stacks, which depends on the
instruction: see jump. completed tells if the instruction had done all its
work by then, which only JSR has not: it pushes after the prefetch.
*/
func (s *State) checkJumpTarget(address uint32, faultPC uint32, completed bool) {
	if address&1 != 0 || s.bus != nil {
		s.probeJumpTarget(address, faultPC, completed)
	}
}

func (s *State) probeJumpTarget(address uint32, faultPC uint32, completed bool) {
	if address&1 != 0 {
		s.raiseJumpError(address, faultPC, false, completed)
	}
	if s.bus != nil {
		s.program = true
		_, ok := s.bus.ReadBus(s.functionCode(), address&addressMask)
		if ok {
			_, ok = s.bus.ReadBus(s.functionCode(), (address+1)&addressMask)
		}
		s.program = false
		if !ok {
			s.raiseJumpError(address, faultPC, true, completed)
		}
	}
}

/*
jump changes the program counter after a branch, a jump or a return, see
checkJumpTarget. The frame of a failed prefetch from the target stacks the
address of the instruction plus 2 for the branches, JMP and the returns.
BSR stacks its target, see jumpStackingTarget, and DBcc and JSR check theirs
before writing anything, with checkJumpTarget.

They are kept small enough to be inlined: the branches are frequent.
*/
func (s *State) jump(address uint32) {
	if address&1 != 0 || s.bus != nil {
		s.probeJump(address)
	}
	s.reg.setPC(address)
}

// jumpStackingTarget is the jump of BSR, whose frame stacks the target
func (s *State) jumpStackingTarget(address uint32) {
	if address&1 != 0 || s.bus != nil {
		s.probeJumpStackingTarget(address)
	}
	s.reg.setPC(address)
}

// The probes stay out of line, the jumps above are inlined
//
//go:noinline
func (s *State) probeJump(address uint32) {
	s.probeJumpTarget(address, s.instructionPC+2, true)
}

//go:noinline
func (s *State) probeJumpStackingTarget(address uint32) {
	s.probeJumpTarget(address, address, true)
}

/*
faultState is what the frame of a bus or an address error needs to know about
how far the current instruction had got. Only the operand being accessed is
noted as the instruction runs: what it means is worked out by faultPC, on the
rare occasion that an access fails.
*/
type faultState struct {
	// access is the last operand accessed, packed in one word to note it
	// with a single store: see noteAccess. 0 if none yet.
	access uint32

	// prefetchedEarly is set by the instructions that prefetch before any of
	// their accesses: MOVEM, UNLK, CMPM and the memory forms of ADDX, SUBX,
	// ABCD and SBCD
	prefetchedEarly bool
}

/*
The writes of MOVE that differ, decoded from the opcode when they fail rather
than worked out on every MOVE. The destination of MOVE is on the bits 11 to 6,
the register before the mode, and the source on the bits 5 to 0.
*/

func isMove(ir uint16) bool {
	return ir&0xc000 == 0 && ir&0x3000 != 0
}

// isMoveWordToPredecrement is a MOVE.W to -(An), that writes once the next
// instruction is on the instruction register: the frame stacks that one
func isMoveWordToPredecrement(ir uint16) bool {
	return ir&0xf000 == 0x3000 && (ir>>6)&7 == modeIndirectPredecrement
}

// isMoveFromMemoryToAbsoluteLong is a MOVE from memory to an absolute long
// address, that writes before the queue catches up
func isMoveFromMemoryToAbsoluteLong(ir uint16) bool {
	srcMode, srcReg := int(ir>>3)&7, int(ir)&7
	return isMove(ir) && ir&0x0fc0 == 0x03c0 &&
		srcMode != modeDataRegister && srcMode != modeAddressRegister &&
		(srcMode != modeExtended || srcReg != modeExtImmediate)
}

const accessWrite = 1 << 24

// noteAccess notes the operand being accessed, see faultState. The size is
// never 0, so neither is access once noted.
func (f *faultState) noteAccess(o *operand, size int, write uint32) {
	f.access = uint32(o.mode) | uint32(o.reg)<<8 | uint32(size)<<16 | write
}

func (f *faultState) accessed() bool { return f.access != 0 }
func (f *faultState) mode() int      { return int(f.access & 0xff) }
func (f *faultState) reg() int       { return int(f.access >> 8 & 0xff) }
func (f *faultState) size() int      { return int(f.access >> 16 & 0xff) }
func (f *faultState) write() bool    { return f.access&accessWrite != 0 }

/*
faultPC is the program counter that the frame of a bus or an address error
stacks for an access of the instruction. The processor stacks how far it had
got, and with its prefetch that is not where the emulator has got. The
prefetch can be:

  - 0: the access through a displacement, (d16,An), (d8,An,Xn) and the same
    relative to the PC, comes before the extension word is replaced on the
    queue: the PC is 2 behind the extension words read.
  - 1: the extension words read, the usual case.
  - 2: the next instruction word was prefetched before the access, the PC is
    2 ahead. So it is for a byte or a word read through -(An), that
    prefetches during the decrement, for the write of a result, that comes
    after the prefetch, and all along the instructions of prefetchedEarly.

The writes to an absolute address are the exception, their extension words
are already on the queue; and a MOVE from memory to an absolute long one
writes before refilling it, with a prefetch of 0.

The rules come from the address errors of the SingleStepTests suite. The bus
errors abort the instruction on the same cycles, so they stack the same. Two
cases have no address error to compare with and follow the rules above: the
write of an instruction that read the same operand before, and a byte access.
*/
func (s *State) faultPC() uint32 {
	return s.reg.getPC() + uint32(2*(s.fault.prefetch(s.ir)-1))
}

func (f *faultState) prefetch(ir uint16) int {
	if f.prefetchedEarly {
		return 2
	}
	if !f.accessed() {
		return 1
	}
	mode, reg, write := f.mode(), f.reg(), f.write()

	prefetch := 1
	switch {
	case mode == modeIndirectDisplacement || mode == modeIndirectIndexed ||
		mode == modeExtended && (reg == modeExtPCDisplacement || reg == modeExtPCIndexed):
		prefetch = 0
	case mode == modeIndirectPredecrement && f.size() != sizeLong:
		prefetch = 2
	}

	switch {
	case write && isMoveFromMemoryToAbsoluteLong(ir):
		prefetch = 0
	case write && mode != modeExtended && prefetch < 2:
		prefetch++
	}
	return prefetch
}

// frameIR is the instruction register that a group 0 frame stacks
func (s *State) frameIR() uint16 {
	if s.fault.write() && isMoveWordToPredecrement(s.ir) {
		return s.peekCodeWord(s.reg.getPC())
	}
	return s.ir
}

/*
Stack access
*/

// push writes before moving the stack pointer, an address error must leave
// the stack where it was for the exception frame
func (s *State) push(value uint32, size int) {
	sp := s.reg.getSP() - uint32(size)
	s.pokeSized(sp, size, value)
	s.reg.setSP(sp)
}

func (s *State) pull(size int) uint32 {
	sp := s.reg.getSP()
	value := s.peekSized(sp, size)
	s.reg.setSP(sp + uint32(size))
	return value
}

/*
Disassembly
*/

// DisasmInstruction disassembles the instruction at the given address,
// returning the text and the address of the next instruction
func (s *State) DisasmInstruction(pc uint32) (string, uint32) {
	next := pc + 2
	ir := getWord(s.memory, pc)
	op := &s.opcodes[ir]
	if op.action == nil {
		return fmt.Sprintf("$%06x %-8s $%04x", pc, "???", ir), next
	}

	text := s.operandsString(ir, op, &next)
	return fmt.Sprintf("$%06x %s", pc, text), next
}

// GetCycles returns the count of CPU cycles since the last reset
func (s *State) GetCycles() uint64 {
	return s.cycles
}

// SetTrace activates tracing of the cpu execution
func (s *State) SetTrace(trace bool) {
	s.trace = trace
}

// GetTrace gets the tracing state of the cpu execution
func (s *State) GetTrace() bool {
	return s.trace
}

// SetMemory changes the memory provider. A memory that implements Bus is
// accessed through it.
func (s *State) SetMemory(mem Memory) {
	s.memory = mem
	s.mem = mem
	s.bus, _ = mem.(Bus)
	s.wordBus = nil
	if s.bus != nil {
		s.mem = &busMemory{s, s.bus}
		s.wordBus, _ = mem.(WordBus)
	}
}

// GetPC returns the program counter
func (s *State) GetPC() uint32 {
	return s.reg.getPC()
}

// SetPC changes the program counter, as a JMP instruction
func (s *State) SetPC(pc uint32) {
	s.reg.setPC(pc)
}

// IsSupervisor tells if the processor is in supervisor mode
func (s *State) IsSupervisor() bool {
	return s.reg.isSupervisor()
}

// GetD returns a data register, from D0 to D7. The Macintosh power on tests
// leave their result on D6 and D7, which is how an emulator can report what
// the Sad Mac shows without rendering it.
func (s *State) GetD(i int) uint32 {
	return s.reg.getD(i)
}

// GetA returns an address register, from A0 to A7. A7 is the stack pointer
// of the mode the processor is in.
func (s *State) GetA(i int) uint32 {
	return s.reg.getA(i)
}

// GetSR returns the status register
func (s *State) GetSR() uint16 {
	return s.reg.getSR()
}

// Save saves the CPU state (registers and cycle counter)
func (s *State) Save(w io.Writer) error {
	err := binary.Write(w, binary.BigEndian, s.cycles)
	if err != nil {
		return err
	}
	err = binary.Write(w, binary.BigEndian, s.reg.data)
	if err != nil {
		return err
	}
	err = binary.Write(w, binary.BigEndian, s.reg.pc)
	if err != nil {
		return err
	}
	err = binary.Write(w, binary.BigEndian, s.reg.sr)
	if err != nil {
		return err
	}
	return binary.Write(w, binary.BigEndian, s.reg.otherSP)
}

// Load loads the CPU state (registers and cycle counter)
func (s *State) Load(r io.Reader) error {
	// Neither a double bus fault nor a trace waiting are saved
	s.halted = false
	s.tracePending = false

	err := binary.Read(r, binary.BigEndian, &s.cycles)
	if err != nil {
		return err
	}
	err = binary.Read(r, binary.BigEndian, &s.reg.data)
	if err != nil {
		return err
	}
	err = binary.Read(r, binary.BigEndian, &s.reg.pc)
	if err != nil {
		return err
	}
	err = binary.Read(r, binary.BigEndian, &s.reg.sr)
	if err != nil {
		return err
	}
	return binary.Read(r, binary.BigEndian, &s.reg.otherSP)
}
