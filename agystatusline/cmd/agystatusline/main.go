// agystatusline reads the JSON payload that the antigravity-cli (agy) pipes to
// a custom status line command via stdin, extracts the fields we care about,
// and prints a compact one-line status string to stdout.
//
// Usage – ~/.gemini/antigravity-cli/settings.json:
//
// {
//   "statusLine": {
//     "type":    "command",
//     "command": "/path/to/agystatusline",
//     "enabled": true
//   }
// }

package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/AgentDrasil/asgard/agystatusline"
	"github.com/AgentDrasil/asgard/pkg/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("agystatusline", flag.ContinueOnError)
	fs.SetOutput(stderr)
	icon := fs.String("icon", "", "style of icons: nf (nerdfont) or emoji")
	showVersion := fs.Bool("version", false, "print build version and exit")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	if *showVersion || (fs.NArg() == 1 && fs.Arg(0) == "version") {
		if _, err := fmt.Fprintln(stdout, version.Get()); err != nil {
			_, _ = fmt.Fprintf(stderr, "agystatusline: writing output: %v\n", err)
			return 1
		}
		return 0
	}

	if *icon != "" && *icon != "nf" && *icon != "emoji" {
		_, _ = fmt.Fprintf(stderr, "agystatusline: invalid --icon value %q. Must be 'nf', 'emoji', or empty.\n", *icon)
		return 1
	}

	data, err := io.ReadAll(stdin)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agystatusline: reading stdin: %v\n", err)
		return 1
	}

	line, _, err := agystatusline.Run(data, *icon)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agystatusline: %v\n", err)
		return 1
	}
	if _, err := fmt.Fprintln(stdout, line); err != nil {
		_, _ = fmt.Fprintf(stderr, "agystatusline: writing output: %v\n", err)
		return 1
	}
	return 0
}
