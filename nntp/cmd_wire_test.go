package nntp

import (
	"strings"
	"testing"
)

// Message-ids are arbitrary poster-chosen bytes, and cmd used to run the
// composed "STAT <id>" line through printf AS THE FORMAT STRING. A legal '%'
// in an id became "%!o(MISSING)" on the wire — every STAT of that article
// 430'd and the health sweep condemned a live release. A CR/LF in an id was
// command injection: replies shifted one command behind for the pooled
// connection's remaining life. (Demo session's adversarial review,
// 2026-08-25.)

func TestCmdSendsPercentIdsVerbatim(t *testing.T) {
	const id = "<part1%4of10.abc@poster>"
	s := newFakeNNTP(t, map[string]string{"STAT": "223 0 " + id})
	defer s.Close()
	c := s.dial(t)

	if _, _, err := c.Stat(id); err != nil {
		t.Fatalf("STAT with %% in the id: %v", err)
	}
	if got := s.lastLine("STAT"); got != "STAT "+id {
		t.Errorf("wire line = %q, want the id verbatim", got)
	}
	if strings.Contains(s.lastLine("STAT"), "MISSING") {
		t.Error("printf mangled the id on the wire")
	}
}

func TestCmdRefusesCRLFInjection(t *testing.T) {
	s := newFakeNNTP(t, map[string]string{
		"STAT": "223 0 <x@x>",
		"BODY": "222 0 <x@x>",
	})
	defer s.Close()
	c := s.dial(t)

	if _, _, err := c.Stat("<evil@x>\r\nBODY <other@x>"); err == nil {
		t.Error("CR/LF-bearing id was sent instead of refused")
	}
	if n := s.count("BODY"); n != 0 {
		t.Errorf("injected BODY executed %d times", n)
	}
	// The refusal happens before any bytes go out, so the connection is
	// still in sync for the next real command.
	if _, _, err := c.Stat("<x@x>"); err != nil {
		t.Errorf("connection unusable after a refused command: %v", err)
	}
}
