package custom

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"orq/cli/custom/commands"

	bartolocli "github.com/orq-ai/bartolo/cli"
	"github.com/spf13/cobra"
)

// Run is the shared entrypoint for both mains, which differ only in the
// generated tree they register. It owns signal handling and the exit-code
// contract - 0 ok, 2 bad invocation (a usage error: bad flag or value, unknown
// command or subcommand, a destructive command without --force), 1 any other
// command error, 130 SIGINT, 143 SIGTERM, and a second signal kills immediately
// rather than waiting on a stuck cleanup - so the two modules cannot drift apart
// again. (orq launch and orq orqi additionally propagate the child's own status.)
//
// apiVersion is the orq API line the generated commands came from. It stays out
// of root.Version, which install.sh and the update check parse as a bare semver,
// and is surfaced through the version template and `orq version` instead.
func Run(version, apiVersion string, traceAPI commands.TraceAPI, registerGenerated func(root *cobra.Command)) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	received := make(chan os.Signal, 1)
	go func() {
		s := <-sigCh
		received <- s
		signal.Stop(sigCh)
		cancel()
	}()

	bartolocli.Init(initConfig(version))

	commands.SetAPIVersion(bartolocli.Root, apiVersion)

	// Before generation, so the spec's sections find our groups already present and docs order wins.
	RegisterHelpGroups(bartolocli.Root)
	registerGenerated(bartolocli.Root)
	Register(bartolocli.Root, traceAPI)
	// Passthrough commands (launch, orqi) disable flag parsing, so cobra
	// parses no flags at all for them — not even the root's own. Take orq's
	// globals typed before the command's own argv and parse them here (see
	// splitPassthroughGlobals).
	globals, rest := splitPassthroughGlobals(bartolocli.Root, os.Args[1:])
	printError := errorPrinter(bartolocli.Root, os.Args[1:], globals)
	if len(globals) > 0 {
		if err := bartolocli.Root.PersistentFlags().Parse(globals); err != nil {
			// A malformed global flag is bad input, not a failed operation, so it
			// maps to the usage exit code like every other flag error.
			usage := bartolocli.NewUsageError(err)
			printError(usage)
			os.Exit(bartolocli.ExitCodeFor(usage))
		}
		bartolocli.Root.SetArgs(rest)
	}
	// Cobra adds the root's --help and --version flags only once the root
	// executes, after it has already split argv to find the command. Until then
	// each is an unknown flag, which cobra assumes takes a value, so
	// `orq --help -o json` swallowed -o as that value and rejected "json" as an
	// unknown command.
	bartolocli.Root.InitDefaultHelpFlag()
	bartolocli.Root.InitDefaultVersionFlag()
	if err := unknownSubcommand(bartolocli.Root, rest); err != nil {
		printError(err)
		os.Exit(bartolocli.ExitCodeFor(err))
	}

	bartolocli.Root.SilenceErrors = true // printError prints it, in the run's format

	// ExecuteContextC, not ExecuteContext, for the command that actually ran:
	// the check's suppression rules are per-command, and root cannot answer
	// which one this was.
	executed, err := bartolocli.Root.ExecuteContextC(ctx)
	if err != nil {
		printError(err)
	}
	var child *commands.ChildExitError
	if errors.As(err, &child) {
		// The child's own status, even after a signal: the child saw it too.
		os.Exit(child.Code)
	}
	if err == nil && executed != nil {
		// Refreshes the cached answer and prints nothing; the notice went out
		// before the command (installUpdateNoticePreRun). The round trip is
		// here so it stays off the command's critical path.
		commands.RefreshUpdateCache(executed)
	}
	select {
	case s := <-received:
		if s == syscall.SIGTERM {
			os.Exit(143) // 128 + SIGTERM(15)
		}
		os.Exit(130) // 128 + SIGINT(2)
	default:
	}
	if err != nil {
		// Route through bartolo's mapping instead of a hardcoded 1: a
		// *bartolocli.UsageError (bad flag, enum/format rejection, destructive
		// command without --force, unknown subcommand) exits 2, a declined
		// destructive prompt (ErrDestructiveRefused) exits 0, everything else 1,
		// so a script can tell a typo from a failed request.
		os.Exit(commands.ExitCode(err))
	}
}

// errorPrinter returns how this run prints a failure: as text, or, when the
// resolved output format is json, as one JSON object on stderr. The format is
// read when the error is printed, so a value cobra parsed on the way is in it.
// A passthrough command (launch, orqi) hands everything after its name to the
// child, so only orq's own globals count there.
func errorPrinter(root *cobra.Command, args, passthroughGlobals []string) func(error) {
	formatArgs := args
	if _, at := leadingGlobals(root, args); at >= 0 {
		formatArgs = passthroughGlobals
	}
	return func(err error) {
		format := commands.ErrorOutputFormat(root, formatArgs, serializationFormat(), stdoutIsTerminal())
		commands.PrintError(bartolocli.Stderr, err, format == "json")
	}
}

// initConfig is the bartolo configuration every orq binary starts with.
func initConfig(version string) *bartolocli.Config {
	return &bartolocli.Config{
		AppName:             "orq",
		EnvPrefix:           "ORQ",
		APIKeyEnvVar:        "ORQ_API_KEY",
		SerializationFormat: serializationFormat(),
		Version:             version,
	}
}

// serializationFormat is what bartolo encodes when it renders no table and no
// -o, ORQ_OUTPUT_FORMAT or `orq default-format` names a format: TOON for a
// person, JSON for a pipe, since only -o json is a contract.
func serializationFormat() string {
	if stdoutIsTerminal() {
		return "toon"
	}
	return "json"
}
