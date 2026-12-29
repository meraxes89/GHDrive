package main

import (
	"os"

	"github.com/meraxes89/GHDrive/internal/cli"
)

func main() {
	os.Exit(cli.Execute(os.Args[1:], cli.DefaultStreams()))
}
