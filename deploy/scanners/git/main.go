// Command git stands in for git in the scanner image. plumber asks git which
// repository it reads, and a check pod holds files and no repository. It
// answers the two questions plumber cannot do without and fails any other,
// which plumber takes as "unknown".
package main

import (
	"fmt"
	"os"
	"strings"
)

func main() {
	args := os.Args[1:]
	if len(args) > 1 && args[0] == "-c" {
		args = args[2:] // a setting, which changes nothing here
	}
	switch strings.Join(args, " ") {
	case "remote get-url origin":
		fmt.Println("https://github.com/" + os.Getenv("CHECK_REPOSITORY"))
	case "rev-parse --show-toplevel":
		dir, err := os.Getwd()
		if err != nil {
			os.Exit(1)
		}
		fmt.Println(dir)
	default:
		os.Exit(1)
	}
}
