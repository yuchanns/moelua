// Command layoutgen regenerates internal/vm/asm_offsets.h and internal/vm/asm_layout_assert_gen.go
// from internal/vm/asm_layout_spec.go by invoking go test with -tags layoutgen and
// MOELUA_UPDATE_LAYOUT=1 so stale compile-time assertions cannot block regeneration.
package main

import (
	"fmt"
	"os"
	"os/exec"
)

func main() {
	cmd := exec.Command("go", "test", "-tags", "layoutgen", "-count=1", "-run", "^TestAsmOffsetsHeaderSync$", ".")
	cmd.Env = append(os.Environ(), "MOELUA_UPDATE_LAYOUT=1")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "layoutgen: %v\n", err)
		os.Exit(1)
	}
}
