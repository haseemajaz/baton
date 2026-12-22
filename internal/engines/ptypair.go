package engines

import "os"

// ptyPair is a pseudo-terminal: Baton reads master, the agent gets slave as
// its stdin, stdout, stderr and controlling terminal.
type ptyPair struct {
	master, slave *os.File
}

func (p *ptyPair) close() {
	if p.slave != nil {
		_ = p.slave.Close()
	}
	_ = p.master.Close()
}
