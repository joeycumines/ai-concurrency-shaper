// Command harnessctl is the test driver helper for the containerized
// integration suites: readiness waits, SSH/PTY execution against isolated agent
// containers, metrics scraping, PromQL queries, simulator control, and signal
// delivery. It imports no package of the product module.
package main

import (
	"flag"
	"fmt"
	"os"
)

const usage = `usage: harnessctl <command> [flags]

commands:
  wait     -metrics URL... -http URL... -ssh SERVICE... -timeout D
  ssh      -target SERVICE -cmd COMMAND -timeout D
  pty      -target SERVICE -script FILE [-timeout D]
  scrape   -url URL -family NAME
  promql   -url URL -query EXPR
  sim      <reset|script|requests|events|release|wait-held|oauth> [-profile P] [-file F] [-timeout D]
  signal   -process NAME -sig HUP|TERM|INT
  keygen   print one fresh random envelope key line
  tlscert  -dir DIR [-host NAME]... [-ip ADDR]... write a CA and server certificate
  authfile -path FILE -access TOKEN [subscription credential flags]
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	command := os.Args[1]
	args := os.Args[2:]
	var err error
	switch command {
	case "wait":
		err = runWait(args)
	case "ssh":
		err = runSSH(args)
	case "pty":
		err = runPTY(args)
	case "scrape":
		err = runScrape(args)
	case "promql":
		err = runPromQL(args)
	case "sim":
		err = runSim(args)
	case "signal":
		err = runSignal(args)
	case "keygen":
		err = runKeygen(args)
	case "tlscert":
		err = runTLSCert(args)
	case "authfile":
		err = runAuthFile(args)
	case "-h", "--help", "help":
		fmt.Print(usage)
		return
	default:
		fmt.Fprintf(os.Stderr, "harnessctl: unknown command %q\n%s", command, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "harnessctl %s: %v\n", command, err)
		os.Exit(1)
	}
}

// newFlagSet returns a FlagSet that reports errors instead of exiting.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("harnessctl "+name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}
