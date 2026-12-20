package iz68000

import "os"

// The 68000 has only 24 address lines. The most significant byte of the
// addresses is ignored, something the Macintosh memory manager relies on to
// store flags on the master pointers.
const addressMask uint32 = 0x00ffffff

// Memory represents the addressable space of the processor. Note that the
// 68000 is big endian and that words and longs are built from the bytes here.
type Memory interface {
	Peek(address uint32) uint8
	Poke(address uint32, value uint8)

	// PeekCode can be used to optimize the memory manager to requests with
	// more locality. It must return the same as a call to Peek()
	PeekCode(address uint32) uint8
}

/*
FunctionCode is what the processor puts on its FC0 to FC2 lines with every bus
cycle: whether it is in supervisor mode, and whether it is reading the program
or anything else. A board with a memory management unit tells the two modes
apart with it.

The instruction stream, the extension words and the operands addressed relative
to the PC are read from the program space; everything else, the stack, the
exception frames and the vector table included, is data. The two reset vectors
are read from the supervisor program space.
*/
type FunctionCode uint8

const (
	FunctionCodeUserData          FunctionCode = 1
	FunctionCodeUserProgram       FunctionCode = 2
	FunctionCodeSupervisorData    FunctionCode = 5
	FunctionCodeSupervisorProgram FunctionCode = 6
)

// IsSupervisor tells if the access was made in supervisor mode
func (fc FunctionCode) IsSupervisor() bool {
	return fc&functionCodeSupervisor != 0
}

// IsProgram tells if the access was to the program space
func (fc FunctionCode) IsProgram() bool {
	return fc&functionCodeProgram != 0
}

/*
Bus can be implemented by a Memory to see the function code of every access
and to fail one with a bus error, as the memory management unit of the Lisa
does with the segments that are not mapped, a write to a read only one or an
access past the limit of a stack.

When the Memory implements it, every access of the processor goes through
ReadBus and WriteBus, and Peek, PeekCode and Poke are left for the
disassembler and for the tools that look at the memory from outside. An access
that answers false is not carried out: the instruction is aborted and the bus
error exception is taken, with the address and the function code of the access
on its frame. A bus error while the processor is stacking the frame of an
earlier bus or address error halts it, see IsHalted().

A word is accessed as two bytes, the high one first, and a long as two words.
The address on the frame is the one of the byte that failed: that of the word
when the word fails on its first byte, as it always does with pages aligned
to an even address. The first byte of a word that fails on its second one has
already been accessed.
*/
type Bus interface {
	ReadBus(fc FunctionCode, address uint32) (value uint8, ok bool)
	WriteBus(fc FunctionCode, address uint32, value uint8) (ok bool)
}

/*
ResetLine can be implemented by a Memory to be told when the RESET instruction
asserts the reset line of the board. The 68000 asserts the line for 124 clocks
and carries on with the next instruction: the processor itself is not reset,
and what the line does to the rest of the board is the board's business. On a
Macintosh Plus, for one, the machine starts again.

ResetDevices is called from inside ExecuteInstruction, before it returns. A
board that resets the processor as well, with Reset(), should note that it
has to and do it once the instruction has returned.

A Memory that does not implement it is not told, and RESET does nothing but
take its time, as it always has.
*/
type ResetLine interface {
	ResetDevices()
}

/*
WordBus can be implemented by a Bus to take a word access in one call, when
the access is a plain one: memory, where the two bytes would be read or written
in turn with no other effect. It is only an optimization: the processor asks
for an aligned word with it first, and handled false, with nothing done, makes
it access the two bytes through the Bus as always. A word that can fail, or
reaches a device, is left to the byte accesses.
*/
type WordBus interface {
	ReadBusWord(fc FunctionCode, address uint32) (value uint16, handled bool)
	WriteBusWord(fc FunctionCode, address uint32, value uint16) (handled bool)
}

func getWord(m Memory, address uint32) uint16 {
	return uint16(m.Peek(address))<<8 | uint16(m.Peek(address+1))
}

func getLong(m Memory, address uint32) uint32 {
	return uint32(getWord(m, address))<<16 | uint32(getWord(m, address+2))
}

func setWord(m Memory, address uint32, value uint16) {
	m.Poke(address, uint8(value>>8))
	m.Poke(address+1, uint8(value))
}

func setLong(m Memory, address uint32, value uint32) {
	setWord(m, address, uint16(value>>16))
	setWord(m, address+2, uint16(value))
}

// FlatMemory puts RAM on the 16Mb addressable by the processor. As it is too
// big to be embedded on the struct, it must be created with NewFlatMemory().
type FlatMemory struct {
	data []uint8
}

// NewFlatMemory returns 16Mb of RAM covering the full address space
func NewFlatMemory() *FlatMemory {
	return &FlatMemory{data: make([]uint8, addressMask+1)}
}

// Peek returns the data on the given address
func (m *FlatMemory) Peek(address uint32) uint8 {
	return m.data[address&addressMask]
}

// PeekCode returns the data on the given address
func (m *FlatMemory) PeekCode(address uint32) uint8 {
	return m.data[address&addressMask]
}

// Poke sets the data at the given address
func (m *FlatMemory) Poke(address uint32, value uint8) {
	m.data[address&addressMask] = value
}

func (m *FlatMemory) loadBinary(filename string, address uint32) error {
	bytes, err := os.ReadFile(filename)
	if err != nil {
		return err
	}

	for i, v := range bytes {
		m.Poke(address+uint32(i), v)
	}

	return nil
}
