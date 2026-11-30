//go:build !cgo || nocext

package cext

import (
	"github.com/yuchanns/moelua/vm"
)

const cextSupported = false

func enableVM(_ *vm.State) error {
	return ErrUnsupported
}

func loadLibVM(_ *vm.State, _, _ string) (vm.Value, error) {
	return vm.NilValue(), ErrUnsupported
}

func preloadLibVM(_ *vm.State, _, _, _ string) error {
	return ErrUnsupported
}
