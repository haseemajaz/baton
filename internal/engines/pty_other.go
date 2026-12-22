//go:build !linux && !darwin

package engines

import "errors"

func openPTY() (*ptyPair, error) {
	return nil, errors.New("pseudo-terminals are supported on linux and darwin only")
}
