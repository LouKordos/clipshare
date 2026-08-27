//go:build ignore

package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

type target struct {
	goos   string
	goarch string
}

func main() {
	currentOnly := flag.Bool("current", false, "build only for the current operating system and architecture")
	outputDir := flag.String("out", "dist", "output directory")
	flag.Parse()

	targets := []target{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"windows", "amd64"},
		{"windows", "arm64"},
		{"darwin", "amd64"},
		{"darwin", "arm64"},
	}
	if *currentOnly {
		targets = []target{{runtime.GOOS, runtime.GOARCH}}
	}

	if err := os.MkdirAll(*outputDir, 0o755); err != nil {
		fatal(err)
	}

	for _, target := range targets {
		name := fmt.Sprintf("clipshare-%s-%s", target.goos, target.goarch)
		if target.goos == "windows" {
			name += ".exe"
		}
		output := filepath.Join(*outputDir, name)
		fmt.Printf("building %s/%s -> %s\n", target.goos, target.goarch, output)

		command := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", output, ".")
		command.Stdout = os.Stdout
		command.Stderr = os.Stderr
		command.Env = append(os.Environ(),
			"CGO_ENABLED=0",
			"GOOS="+target.goos,
			"GOARCH="+target.goarch,
		)
		if err := command.Run(); err != nil {
			fatal(err)
		}
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "build failed:", err)
	os.Exit(1)
}
