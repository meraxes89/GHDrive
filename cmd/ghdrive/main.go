package main

import (
	"fmt"
	"os"
)

const version = "0.0.1-dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Printf("ghdrive %s\n", version)
		return
	}
	fmt.Printf("ghdrive %s — encrypted object storage on GitHub Releases\n", version)
	fmt.Println("scaffold initialized; see docs/ARCHITECTURE.md for subsystem plan")
}
