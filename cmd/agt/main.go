package main

import (
	"os"

	"github.com/02-OS/agt/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args))
}
