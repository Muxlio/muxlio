// Command muxlio-mcp serves Muxlio tools over stdio or Streamable HTTP.
package main

import (
	"fmt"
	"os"

	"github.com/muxlio/muxlio-core/internal/mcp"
)

var Version = "0.2.0"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(Version)
		return
	}
	mcp.Version = Version
	mcp.Main()
}
