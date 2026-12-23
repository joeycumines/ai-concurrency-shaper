// Command rotatingcred is an offline stand-in for a short-lived upstream
// credential: every run prints a new value, so an integration suite can prove
// the proxy re-resolves an exec: source per upstream hop instead of reusing the
// first hop's credential. It reads no environment and keeps no state: the
// nanosecond clock and the process id make concurrent runs distinct.
package main

import (
	"fmt"
	"os"
	"time"
)

func main() {
	fmt.Printf("rotating-key-%d-%d", time.Now().UnixNano(), os.Getpid())
}
