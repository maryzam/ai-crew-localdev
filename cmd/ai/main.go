package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/maryzam/ai-crew-localdev/internal/product/cli"
	"github.com/maryzam/ai-crew-localdev/internal/product/up"
)

func main() {
	err := cli.Execute()
	var exit up.ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.Code)
	}
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ai: %v\n", err)
		os.Exit(1)
	}
}
