// Command FlakeRadar runs a command several times and reports how often it
// passes and how much its run time varies.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"strconv"
	"syscall"

	"golang.org/x/term"

	"github.com/dan2756/FlakeRadar/internal/runner"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

const usage = `Usage: FlakeRadar [flags] [--] command [args...]
       FlakeRadar [flags] 'shell command'

Run a command several times and report how often it passes and how long
it takes. A single argument containing spaces or shell syntax is run with
sh -c.

Flags:
  -n, --runs N          number of runs (default 10)
  -j, --parallel N      run up to N at once (default 1)
  -t, --timeout D       kill a run after D (e.g. 30s, 2m) and count it as a
                        failure; the whole process group is killed
      --fail-fast       stop at the first failure
      --until-fail      keep going until a run fails: up to -n runs if -n
                        is given, with no limit otherwise
      --warmup K        run K runs first, one at a time, and leave them out
                        of the timing stats (they still count as passes or
                        fails)
      --threshold P     minimum pass rate, in percent, for exit status 0
                        (default 100)
      --json            print the result as JSON: every run plus a summary
      --show-output N   show the last N lines of the first failed run's
                        output (default 50, 0 for all that was kept)
  -q, --quiet           show neither command output nor progress
  -v, --verbose         stream every run's output as it happens, each line
                        prefixed with its run number
  -h, --help            show this help
      --version         print the version and exit

Output is captured rather than streamed; the last 1 MiB of the first failed
run's output is kept. On a terminal, a progress line shows "." for each pass
and "F" for each failure.

With --fail-fast or --until-fail, runs still in flight when a failure comes
in are killed and left out. Ctrl-C does the same and reports what finished.

Exit status is 0 if the pass rate is at least --threshold, 1 if not, 2 on
usage errors and 130 if interrupted.
`

// console is where FlakeRadar writes, and what it knows about the terminal.
type console struct {
	stdout, stderr io.Writer
	tty            bool // stderr is a terminal
	width          int  // its width in columns, 0 if unknown
}

func main() {
	con := console{stdout: os.Stdout, stderr: os.Stderr}
	if fd := int(os.Stderr.Fd()); term.IsTerminal(fd) {
		con.tty = true
		con.width, _, _ = term.GetSize(fd)
	}

	// Losing the terminal (SIGHUP) or whoever reads stdout (SIGPIPE, as in
	// FlakeRadar -v ... | head) winds FlakeRadar down like Ctrl-C, so the
	// runs in flight are killed rather than left running unsupervised.
	// Under nohup, SIGHUP stays ignored.
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGPIPE}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(context.Background(), sigs...)
	go func() {
		// After the first Ctrl-C, FlakeRadar winds down and reports; a second
		// one gets the default behaviour and exits at once. SIGHUP and
		// SIGPIPE stay caught, so that writing to the lost output fails
		// instead of killing FlakeRadar before it has killed the runs.
		<-ctx.Done()
		signal.Reset(os.Interrupt, syscall.SIGTERM)
	}()
	code := run(ctx, os.Args[1:], con)
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, con console) int {
	stdout, stderr := con.stdout, con.stderr
	opts, err := parseArgs(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprint(stdout, usage)
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "FlakeRadar: %v\nRun 'FlakeRadar --help' for usage.\n", err)
		return 2
	case opts.version:
		fmt.Fprintf(stdout, "FlakeRadar %s\n", buildVersion())
		return 0
	}

	if _, err := exec.LookPath(opts.argv[0]); err != nil {
		fmt.Fprintf(stderr, "FlakeRadar: %v\n", err)
		return 2
	}

	cfg := runner.Config{
		Argv:     opts.argv,
		Runs:     opts.runs,
		Parallel: opts.parallel,
		Timeout:  opts.timeout,
		Warmup:   opts.warmup,

		StopOnFailure: opts.failFast || opts.untilFail,
	}
	var prog *progress
	switch {
	case opts.verbose:
		// With --json, stdout is for the JSON alone.
		var out io.Writer = &lockedWriter{w: stdout}
		if opts.json {
			out = &lockedWriter{w: stderr}
		}
		width := len(strconv.Itoa(opts.runs))
		cfg.Tee = func(index int) io.WriteCloser {
			return newPrefixWriter(out, fmt.Sprintf("[%*d] ", width, index))
		}
	case con.tty && !opts.quiet:
		prog = newProgress(stderr, opts.runs, con.width)
		cfg.OnResult = prog.add
	}

	results, err := runner.Run(ctx, cfg)
	if prog != nil {
		prog.finish()
	}
	if err != nil {
		fmt.Fprintf(stderr, "FlakeRadar: %v\n", err)
		return 2
	}
	interrupted := ctx.Err() != nil
	if interrupted && len(results) == 0 {
		fmt.Fprintln(stderr, "FlakeRadar: interrupted before any run finished")
		return 130
	}

	s := summarize(results, opts.threshold)
	switch {
	case interrupted:
		s.stopped = stoppedInterrupted
	case cfg.StopOnFailure && len(s.failed) > 0 && (opts.runs == 0 || s.runs < opts.runs):
		s.stopped = stoppedFailure
	}
	switch {
	case opts.json:
		if err := writeJSON(stdout, opts, results, s); err != nil {
			// A closed output pipe (FlakeRadar --json ... | head) is an
			// interrupt, the same as -v. The write can fail with EPIPE
			// before SIGPIPE cancels ctx, and that is not a usage error.
			if ctx.Err() != nil || errors.Is(err, syscall.EPIPE) {
				return 130
			}
			fmt.Fprintf(stderr, "FlakeRadar: %v\n", err)
			return 2
		}
	default:
		if len(s.failed) > 0 && !opts.quiet && !opts.verbose {
			writeOutput(stdout, s.failed[0], opts.showOutput)
		}
		if opts.verbose {
			fmt.Fprintln(stdout)
		}
		writeReport(stdout, opts.display, s)
	}
	switch {
	case interrupted:
		return 130
	case !s.ok():
		return 1
	}
	return 0
}

func buildVersion() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return version
}
