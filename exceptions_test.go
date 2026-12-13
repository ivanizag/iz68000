package iz68000

import "testing"

/*
The trace, from the "Tracing" section of the MC68000 user's manual. The
SingleStepTests suite stops with the instruction and can't show it.
*/

// traceFrame reads the SR and the PC of a group 1 or 2 frame
func traceFrame(m Memory, sp uint32) (uint16, uint32) {
	return getWord(m, sp), getLong(m, sp+2)
}

func TestTraceAfterAnInstruction(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x4e71, // $1000 NOP
		0x4e71, // $1002 NOP
	})
	s.reg.setSR(0xa700) // Trace on

	s.ExecuteInstruction()
	if s.reg.getPC() != 0x1002 {
		t.Fatalf("The PC is $%06x, the trace comes before the next instruction", s.reg.getPC())
	}

	// The trace is taken, and then the first instruction of its handler
	s.ExecuteInstruction()
	if s.reg.getPC() != handlerTrace+2 {
		t.Errorf("The PC is $%06x, it should be on the handler of the trace", s.reg.getPC())
	}
	if s.reg.getSR()&flagT != 0 {
		t.Error("The handler should run with the trace off")
	}
	sr, pc := traceFrame(m, s.reg.getSP())
	if sr != 0xa700 || pc != 0x1002 {
		t.Errorf("The frame has SR $%04x and PC $%06x, it should be $a700 and $1002", sr, pc)
	}
}

// The T bit is looked at as the instruction starts: the one that sets it is
// not traced, the one that clears it is
func TestTraceStartsAfterTheInstructionThatSetsIt(t *testing.T) {
	s, _ := buildBusCPU([]uint16{
		0x007c, 0x8000, // $1000 ORI.W #$8000,SR
		0x4e71, // $1004 NOP
		0x4e71, // $1006 NOP
	})

	runSteps(s, 2)
	if s.reg.getPC() != 0x1006 {
		t.Fatalf("The PC is $%06x, the ORI should not be traced", s.reg.getPC())
	}
	s.ExecuteInstruction()
	if s.reg.getPC() != handlerTrace+2 {
		t.Errorf("The PC is $%06x, the NOP should be traced", s.reg.getPC())
	}
}

func TestTheInstructionThatClearsTheTraceIsTraced(t *testing.T) {
	s, _ := buildBusCPU([]uint16{
		0x027c, 0x7fff, // $1000 ANDI.W #$7fff,SR
		0x4e71, // $1004 NOP
	})
	s.reg.setSR(0xa700)

	runSteps(s, 2)
	if s.reg.getPC() != handlerTrace+2 {
		t.Errorf("The PC is $%06x, the ANDI should be traced", s.reg.getPC())
	}
}

// An instruction that traps is traced after the trap: the trace frame has the
// handler of the trap, which runs once the trace returns
func TestTraceOfATrap(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x4e40, // TRAP #0
	})
	s.reg.setSR(0xa700)

	runSteps(s, 2)
	if s.reg.getPC() != handlerTrace+2 {
		t.Fatalf("The PC is $%06x, it should be on the handler of the trace", s.reg.getPC())
	}
	_, pc := traceFrame(m, s.reg.getSP())
	if pc != handlerTrap0 {
		t.Errorf("The trace frame has PC $%06x, it should be the handler of the trap", pc)
	}
}

// An instruction that could not be executed is not traced
func TestNoTraceOfAnIllegalInstruction(t *testing.T) {
	s, _ := buildBusCPU([]uint16{
		0x4e7b, // MOVEC, nothing on the 68000
	})
	s.reg.setSR(0xa700)

	runSteps(s, 2)
	// The exception, and then the first instruction of its handler
	if s.reg.getPC() != handlerIllegal+2 {
		t.Errorf("The PC is $%06x, the handler of ILLEGAL should run, not the trace", s.reg.getPC())
	}
}

func TestNoTraceAfterABusError(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x3039, 0x0000, 0x4000, // MOVE.W ($4000).L,D0
	})
	m.invalidFrom, m.invalidTo = 0x4000, 0x4fff
	s.reg.setSR(0xa700)

	runSteps(s, 2)
	if s.reg.getPC() != handlerBusError+2 {
		t.Errorf("The PC is $%06x, the handler of the bus error should run, not the trace", s.reg.getPC())
	}
}

// The trace is taken before an interrupt waiting at the same time, so the
// interrupt frame has the handler of the trace
func TestTraceBeforeAnInterrupt(t *testing.T) {
	s, m := buildBusCPU([]uint16{
		0x4e71, // NOP
	})
	s.reg.setSR(0xa000) // Trace on, interrupts on
	s.ExecuteInstruction()

	s.SetIRQ(1)
	s.ExecuteInstruction()
	if s.reg.getPC() != handlerLevel1+2 {
		t.Fatalf("The PC is $%06x, it should be on the handler of the interrupt", s.reg.getPC())
	}
	_, pc := traceFrame(m, s.reg.getSP())
	if pc != handlerTrace {
		t.Errorf("The interrupt frame has PC $%06x, it should be the handler of the trace", pc)
	}
}

// STOP is traced, and the trace gets the processor going again
func TestTraceOfStop(t *testing.T) {
	s, _ := buildBusCPU([]uint16{
		0x4e72, 0xa700, // STOP #$a700
	})
	s.reg.setSR(0xa700)

	runSteps(s, 2)
	if s.reg.getPC() != handlerTrace+2 {
		t.Errorf("The PC is $%06x, the trace should take the processor out of STOP", s.reg.getPC())
	}
}

// An exception raised by the fetch of the opcode is charged from the start of
// that instruction, not of the one before
func TestIllegalInstructionCycles(t *testing.T) {
	s, m := buildTestCPU([]uint16{
		0x4e71, // NOP
		0x4e7b, // MOVEC, nothing on the 68000
	})
	setLong(m, vectorIllegalInstruction*4, 0x3000)

	start := s.GetCycles()
	runSteps(s, 2)
	if got := s.GetCycles() - start; got != 4+34 {
		t.Errorf("NOP and MOVEC took %v cycles, they should take %v", got, 4+34)
	}
}
