package iz68000

/*
	Tests from https://github.com/SingleStepTests/m68000, the TomHarte style
	tests for the 68000 generated with the microcoded core of MAME.

	The tests are disabled by default because they require a huge download.
	To enable them, clone the repo and change ProcessorTestsEnable and
	ProcessorTestsPath:

		git clone https://github.com/SingleStepTests/m68000 m68000-tests

	The .json.bin files are read as they are, there is no need to run the
	decode.py script of the repo.

	Know issues:
		- The cycles of the instructions aborted by an address error (Note 1)
		- MOVE.L, ADDX.L, SUBX.L and CMPM.L aborted by an address error on
		  their second operand (Note 3)
		- The tests of STOP are skipped (Note 4)
		- The N and V flags of ABCD, SBCD and NBCD (Note 5)
		- The cycles of the CHK trap and of some bit operations (Note 6)

	Note 1: an address error aborts the instruction part way through, after a
	number of cycles that depends on the instruction and on the addressing
	mode. Only a fixed approximation is charged, so those cycle counts are not
	compared. Everything else is.

	Note 3 is the bus cycles of the real processor showing through when an
	address error aborts an instruction, which an emulator with instruction
	level timing can't reproduce. The rest of the frame of the group 0
	exceptions is compared, the program counter, the instruction register
	and the status word included: see faultPC for how far the prefetch has
	got when an access fails.

	Note 6: the trap of CHK takes 38 or 40 cycles, and the bit operations on a
	data register two more for the high bit numbers. The condition that picks
	between them is not the one used here on every case.

	Note 5: the manual leaves N and V undefined for the decimal instructions,
	the V here does not always agree with the microcode of MAME. A handful of
	SBCD scenarios also differ on the result itself, all of them with operands
	holding digits above 9, which is not valid decimal input.

	Each test is dispatched using the opcode on the prefetch queue, the tests
	of the instructions not implemented yet are skipped.

	The memory of the tests implements Bus, so the function code of every
	access is checked against the bus cycles of the test to the same address,
	see checkFunctionCodes.

	The tests end with the instruction: the ones that start with the T bit
	set do not include the trace exception that follows. The trace is tested
	in exceptions_test.go.
*/

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

var ProcessorTestsEnable = false
var ProcessorTestsPath = "../m68000-tests/v1/"
var ProcessorTestsCheckCycles = true // Note 1
var ProcessorTestsCheckFunctionCodes = true

/*
The tests set the program counter with the m_au register of MAME, the address
of the next prefetch. It is 4 bytes ahead of the instruction being executed.
*/
const prefetchAhead = 4

// Note 4: the final states of STOP can't be reached by executing a single
// instruction, the processor is halted there and the tests carry on to
// whatever woke it up.
var skippedFiles = map[string]bool{
	"STOP.json.bin": true,
}

type scenarioState struct {
	d        [8]uint32
	a        [7]uint32
	usp      uint32
	ssp      uint32
	sr       uint32
	pc       uint32
	prefetch [2]uint32
	ram      [][2]uint32
}

type scenario struct {
	name         string
	initial      scenarioState
	final        scenarioState
	cycles       int
	transactions []transaction
}

/*
transaction is a bus cycle of the test. The idle ones are not kept. The read
and write address errors, kinds 4 and 5, are cycles that the processor started
but did not carry out: the address strobe is never asserted.
*/
type transaction struct {
	kind    uint8
	fc      uint8
	address uint32
	uds     bool
	lds     bool
}

const (
	transactionIdle         = 0
	transactionWrite        = 1
	transactionRead         = 2
	transactionTAS          = 3
	transactionReadAddrErr  = 4
	transactionWriteAddrErr = 5
)

func TestHarteM68000(t *testing.T) {
	if !ProcessorTestsEnable {
		t.Skip("SingleStepTests/m68000 are not enabled")
	}

	files, err := filepath.Glob(ProcessorTestsPath + "*.json.bin")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("No tests found on %s", ProcessorTestsPath)
	}
	sort.Strings(files)

	for _, file := range files {
		file := file
		name := filepath.Base(file)
		if skippedFiles[name] {
			continue // Note 4
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testFile(t, file)
		})
	}
}

func testFile(t *testing.T, filename string) {
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}

	scenarios, err := decodeScenarios(data)
	if err != nil {
		t.Fatal(err)
	}

	m := &recordingMemory{}
	s := NewM68000(m)

	run, skipped := 0, 0
	for i := range scenarios {
		sc := &scenarios[i]
		if s.opcodes[uint16(sc.initial.prefetch[0])].action == nil {
			// The instruction is not implemented yet
			skipped++
			continue
		}
		run++
		t.Run(sc.name, func(t *testing.T) {
			m.reset()
			testScenario(t, s, m, sc)
		})
	}
	t.Logf("%d scenarios run, %d skipped", run, skipped)
}

func testScenario(t *testing.T, s *State, m *recordingMemory, sc *scenario) {
	// Setup the CPU. The stack pointers are assigned without going through
	// setSR() to avoid its swapping logic.
	for i := 0; i < 8; i++ {
		s.reg.data[regD0+i] = sc.initial.d[i]
	}
	for i := 0; i < 7; i++ {
		s.reg.data[regA0+i] = sc.initial.a[i]
	}
	s.reg.sr = uint16(sc.initial.sr) & srMask
	if s.reg.isSupervisor() {
		s.reg.setSP(sc.initial.ssp)
		s.reg.otherSP = sc.initial.usp
	} else {
		s.reg.setSP(sc.initial.usp)
		s.reg.otherSP = sc.initial.ssp
	}
	s.reg.setPC(sc.initial.pc - prefetchAhead)

	// Nothing is left over from the scenario before: the tests end before
	// the trace exception of the instructions that start with T set
	s.tracePending = false
	s.halted = false
	s.stopped = false

	// The prefetched words are written first, the RAM of the test wins if it
	// also defines them
	setWord(m, s.reg.getPC(), uint16(sc.initial.prefetch[0]))
	setWord(m, s.reg.getPC()+2, uint16(sc.initial.prefetch[1]))
	for _, e := range sc.initial.ram {
		m.Poke(e[0], uint8(e[1]))
	}

	// Execute the instruction
	m.accesses = m.accesses[:0]
	start := s.GetCycles()
	s.ExecuteInstruction()

	// Check the result
	for i := 0; i < 8; i++ {
		assertReg(t, sc, fmt.Sprintf("D%d", i), s.reg.getD(i), sc.final.d[i])
	}
	for i := 0; i < 7; i++ {
		assertReg(t, sc, fmt.Sprintf("A%d", i), s.reg.getA(i), sc.final.a[i])
	}
	assertReg(t, sc, "USP", s.reg.getUSP(), sc.final.usp)
	assertReg(t, sc, "SSP", supervisorSP(s), sc.final.ssp)
	assertReg(t, sc, "PC", s.reg.getPC()+prefetchAhead, sc.final.pc)
	assertFlags(t, sc, s.reg.getSR(), uint16(sc.final.sr)&srMask)

	for _, e := range sc.final.ram {
		if value := uint32(m.Peek(e[0])); value != e[1] {
			t.Errorf("Memory at $%06x is $%02x and should be $%02x for %s",
				e[0], value, e[1], sc)
		}
	}

	if ProcessorTestsCheckFunctionCodes {
		checkFunctionCodes(t, m, sc)
	}

	if ProcessorTestsCheckCycles && !s.lastExceptionAborted { // Note 1
		cycles := int(s.GetCycles() - start)
		if cycles != sc.cycles {
			t.Errorf("Took %v cycles, it should be %v for %s", cycles, sc.cycles, sc)
		}
	}
}

/*
checkFunctionCodes compares the function code of every access with the one of
the bus cycles of the test to the same word. The accesses are not compared one
to one: the emulator reads the words the processor had on its prefetch queue,
and does not prefetch past the instruction as the processor does, so only the
addresses both of them reached are checked.
*/
func checkFunctionCodes(t *testing.T, m *recordingMemory, sc *scenario) {
	type key struct {
		address uint32
		write   bool
	}
	seen := make(map[key][]uint8)
	for _, tr := range sc.transactions {
		address := tr.address & addressMask &^ 1
		switch tr.kind {
		case transactionRead:
			seen[key{address, false}] = append(seen[key{address, false}], tr.fc)
		case transactionWrite:
			seen[key{address, true}] = append(seen[key{address, true}], tr.fc)
		case transactionTAS:
			seen[key{address, false}] = append(seen[key{address, false}], tr.fc)
			seen[key{address, true}] = append(seen[key{address, true}], tr.fc)
		}
	}

	for _, a := range m.accesses {
		fcs, found := seen[key{a.address &^ 1, a.write}]
		if !found {
			continue
		}
		matched := false
		for _, fc := range fcs {
			matched = matched || fc == uint8(a.fc)
		}
		if !matched {
			kind := "Read"
			if a.write {
				kind = "Write"
			}
			t.Errorf("%s of $%06x with function code %d, the test has %v for %s",
				kind, a.address, a.fc, fcs, sc)
			return
		}
	}
}

// supervisorSP returns the supervisor stack pointer, wherever it is stored
func supervisorSP(s *State) uint32 {
	if s.reg.isSupervisor() {
		return s.reg.getSP()
	}
	return s.reg.otherSP
}

func assertReg(t *testing.T, sc *scenario, name string, actual uint32, wanted uint32) {
	if actual != wanted {
		t.Errorf("Register %s is $%08x and should be $%08x for %s", name, actual, wanted, sc)
	}
}

func assertFlags(t *testing.T, sc *scenario, actual uint16, wanted uint16) {
	if actual != wanted {
		t.Errorf("%016b flag diffs, they are %04x and should be %04x for %s",
			actual^wanted, actual, wanted, sc)
	}
}

func (sc *scenario) String() string {
	return fmt.Sprintf("%s (opcode $%04x)", sc.name, sc.initial.prefetch[0])
}

/*
Decoding of the .json.bin files. The layout is the one implemented by the
decode.py script of the test repo, little endian and without padding.
*/

const (
	magicFile        = 0x1A3F5D71
	magicTest        = 0xABC12367
	magicName        = 0x89ABCDEF
	magicState       = 0x01234567
	magicTransaction = 0x456789AB
)

type binReader struct {
	data []byte
	pos  int
	err  error
}

func (r *binReader) u8() uint8 {
	if r.err != nil || r.pos+1 > len(r.data) {
		r.fail()
		return 0
	}
	value := r.data[r.pos]
	r.pos++
	return value
}

func (r *binReader) u16() uint16 {
	if r.err != nil || r.pos+2 > len(r.data) {
		r.fail()
		return 0
	}
	value := binary.LittleEndian.Uint16(r.data[r.pos:])
	r.pos += 2
	return value
}

func (r *binReader) u32() uint32 {
	if r.err != nil || r.pos+4 > len(r.data) {
		r.fail()
		return 0
	}
	value := binary.LittleEndian.Uint32(r.data[r.pos:])
	r.pos += 4
	return value
}

func (r *binReader) fail() {
	if r.err == nil {
		r.err = fmt.Errorf("unexpected end of file at %d", r.pos)
	}
}

// block reads the size and magic number that prefix each section
func (r *binReader) block(magic uint32) {
	r.u32() // The size of the block, not needed to walk it
	if found := r.u32(); found != magic && r.err == nil {
		r.err = fmt.Errorf("bad magic number $%08x, expected $%08x at %d", found, magic, r.pos-4)
	}
}

func decodeScenarios(data []byte) ([]scenario, error) {
	r := &binReader{data: data}

	if magic := r.u32(); magic != magicFile {
		return nil, fmt.Errorf("bad file magic number $%08x", magic)
	}
	count := r.u32()

	scenarios := make([]scenario, 0, count)
	for i := uint32(0); i < count && r.err == nil; i++ {
		var sc scenario
		r.block(magicTest)
		sc.name = r.name()
		sc.initial = r.state()
		sc.final = r.state()
		sc.cycles, sc.transactions = r.transactions()
		scenarios = append(scenarios, sc)
	}
	return scenarios, r.err
}

func (r *binReader) name() string {
	r.block(magicName)
	length := int(r.u32())
	if r.err != nil || r.pos+length > len(r.data) {
		r.fail()
		return ""
	}
	value := string(r.data[r.pos : r.pos+length])
	r.pos += length
	return value
}

func (r *binReader) state() scenarioState {
	var st scenarioState
	r.block(magicState)

	for i := 0; i < 8; i++ {
		st.d[i] = r.u32()
	}
	for i := 0; i < 7; i++ {
		st.a[i] = r.u32()
	}
	st.usp = r.u32()
	st.ssp = r.u32()
	st.sr = r.u32()
	st.pc = r.u32()
	st.prefetch[0] = r.u32()
	st.prefetch[1] = r.u32()

	// The RAM is stored as words, they are split in bytes as the tests of the
	// 8 bit processors do
	count := r.u32()
	if r.err != nil {
		return st
	}
	st.ram = make([][2]uint32, 0, 2*count)
	for i := uint32(0); i < count; i++ {
		address := r.u32()
		value := r.u16()
		st.ram = append(st.ram,
			[2]uint32{address, uint32(value >> 8)},
			[2]uint32{address | 1, uint32(value & 0xff)})
	}
	return st
}

// transactions reads the bus activity: the total cycle count and the bus
// cycles that are not idle
func (r *binReader) transactions() (int, []transaction) {
	r.block(magicTransaction)
	cycles := int(r.u32())
	count := r.u32()

	var list []transaction
	for i := uint32(0); i < count && r.err == nil; i++ {
		kind := r.u8()
		r.u32() // Cycles of this transaction
		if kind == transactionIdle {
			continue
		}
		var tr transaction
		tr.kind = kind
		tr.fc = uint8(r.u32())
		tr.address = r.u32()
		r.u32() // The data bus
		tr.uds = r.u32() != 0
		tr.lds = r.u32() != 0
		list = append(list, tr)
	}
	return cycles, list
}

/*
sparseMemory is used instead of FlatMemory to avoid allocating 16Mb per test
*/

type sparseMemory struct {
	data map[uint32]uint8
}

func (m *sparseMemory) reset() {
	m.data = make(map[uint32]uint8)
}

func (m *sparseMemory) Peek(address uint32) uint8 {
	return m.data[address&addressMask]
}

func (m *sparseMemory) PeekCode(address uint32) uint8 {
	return m.data[address&addressMask]
}

func (m *sparseMemory) Poke(address uint32, value uint8) {
	m.data[address&addressMask] = value
}

/*
recordingMemory is a sparseMemory that implements Bus, to record the function
code of every access
*/
type recordingMemory struct {
	sparseMemory
	accesses []busAccess
}

type busAccess struct {
	fc      FunctionCode
	address uint32
	write   bool
}

func (m *recordingMemory) ReadBus(fc FunctionCode, address uint32) (uint8, bool) {
	m.accesses = append(m.accesses, busAccess{fc, address, false})
	return m.data[address], true
}

func (m *recordingMemory) WriteBus(fc FunctionCode, address uint32, value uint8) bool {
	m.accesses = append(m.accesses, busAccess{fc, address, true})
	m.data[address] = value
	return true
}
