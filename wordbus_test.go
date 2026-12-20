package iz68000

import (
	"reflect"
	"testing"
)

/*
wordMemory is an mmuMemory that takes the words through WordBus, except those
it refuses: it declines them, and the processor goes byte by byte as without
it. It records the two bytes of a word it takes, as the processor would access
them, so that the accesses can be compared with the ones of an mmuMemory.
*/
type wordMemory struct {
	mmuMemory
	words int // the words taken through WordBus
}

func (m *wordMemory) plain(address uint32, write bool) bool {
	for _, a := range []uint32{address, address + 1} {
		if a >= m.invalidFrom && a <= m.invalidTo ||
			write && a >= m.readOnlyFrom && a <= m.readOnlyTo {
			return false
		}
	}
	return true
}

func (m *wordMemory) ReadBusWord(fc FunctionCode, address uint32) (uint16, bool) {
	if !m.plain(address, false) {
		return 0, false
	}
	m.words++
	high, _ := m.recordingMemory.ReadBus(fc, address)
	low, _ := m.recordingMemory.ReadBus(fc, address+1)
	return uint16(high)<<8 | uint16(low), true
}

func (m *wordMemory) WriteBusWord(fc FunctionCode, address uint32, value uint16) bool {
	if !m.plain(address, true) {
		return false
	}
	m.words++
	m.recordingMemory.WriteBus(fc, address, uint8(value>>8))
	m.recordingMemory.WriteBus(fc, address+1, uint8(value))
	return true
}

var wordBusProgram = []uint16{
	0x23fc, 0x1234, 0x5678, 0x0000, 0x4000, // $1000 MOVE.L #$12345678,($4000).L
	0x3239, 0x0000, 0x4002, // $100a MOVE.W ($4002).L,D1
	0x52b9, 0x0000, 0x4000, // $1010 ADDQ.L #1,($4000).L
	0x2439, 0x0000, 0x4000, // $1016 MOVE.L ($4000).L,D2
	0x1639, 0x0000, 0x4001, // $101c MOVE.B ($4001).L,D3
	0x4879, 0x0000, 0x4004, // $1022 PEA ($4004).L
}

// The words taken through WordBus leave everything as the bytes would
func TestWordBusIsTheSameAsTheBytes(t *testing.T) {
	plainCPU, plain := buildBusCPU(wordBusProgram)
	w := &wordMemory{mmuMemory: mmuMemory{invalidFrom: 1, readOnlyFrom: 1}}
	wordCPU := startBusCPU(w, &w.mmuMemory, wordBusProgram)
	plain.accesses, w.accesses = nil, nil

	runSteps(plainCPU, 6)
	runSteps(wordCPU, 6)

	if w.words == 0 {
		t.Fatal("No word went through WordBus")
	}
	if plainCPU.reg != wordCPU.reg {
		t.Errorf("The registers are %v, they should be %v", wordCPU.reg, plainCPU.reg)
	}
	if plainCPU.cycles != wordCPU.cycles {
		t.Errorf("The cycles are %v, they should be %v", wordCPU.cycles, plainCPU.cycles)
	}
	if !reflect.DeepEqual(plain.accesses, w.accesses) {
		t.Errorf("The accesses are\n%v\nthey should be\n%v", w.accesses, plain.accesses)
	}
	if got := getLong(w, 0x4000); got != 0x12345679 {
		t.Errorf("($4000) is $%08x, it should be $12345679", got)
	}
}

// A word the WordBus declines is accessed byte by byte, and its bus error is
// the one without WordBus
func TestWordBusDeclinedGoesByTheBytes(t *testing.T) {
	w := &wordMemory{mmuMemory: mmuMemory{invalidFrom: 0x4000, invalidTo: 0x4fff, readOnlyFrom: 1}}
	s := startBusCPU(w, &w.mmuMemory, []uint16{
		0x7001,                 // $1000 MOVEQ #1,D0
		0x3039, 0x0000, 0x4000, // $1002 MOVE.W ($4000).L,D0
	})

	runSteps(s, 2)

	if s.lastExceptionVector != vectorBusError {
		t.Fatalf("The exception is %v, it should be the bus error", s.lastExceptionVector)
	}
	if s.reg.getD(0) != 1 {
		t.Errorf("D0 is $%08x, the read should not have reached it", s.reg.getD(0))
	}
	checkFrame(t, readGroupZeroFrame(&w.mmuMemory, s.reg.getSP()), groupZeroFrame{
		status:  0x3039&0xffe0 | statusRead | uint32(FunctionCodeSupervisorData),
		address: 0x4000,
		ir:      0x3039,
		sr:      0x2700,
		pc:      0x1008,
	})
}
