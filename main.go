package main

import (
	"fmt"
	"os"

	"github.com/openapi/openapi-alex/cmd"
)

func main() {
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
