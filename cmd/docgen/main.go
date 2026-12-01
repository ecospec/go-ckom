package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
)

func main() {
	os.Exit(command(os.Args[1:], os.Stdout, os.Stderr))
}

func command(args []string, stdout, stderr io.Writer) int {
	if err := run(args, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "docgen:", err)
		return 1
	}
	return 0
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("docgen", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", ".", "repository root")
	write := flags.Bool("write", false, "write generated documentation and remove stale reference pages")
	check := flags.Bool("check", false, "check generated documentation for drift")
	i18n := flags.Bool("check-i18n", false, "check English and Simplified Chinese source parity")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: docgen [flags]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	if !*write && !*check && !*i18n {
		return errors.New("specify --write, --check, or --check-i18n")
	}
	if *write && *check {
		return errors.New("--write and --check cannot be combined")
	}
	if *i18n {
		if err := checkI18n(*root); err != nil {
			return err
		}
	}
	if *write || *check {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		artifacts, err := RenderAll(ctx, *root)
		if err != nil {
			return err
		}
		if err := syncArtifacts(*root, artifacts, *write); err != nil {
			return err
		}
	}
	fmt.Fprintln(stdout, "Documentation action completed.")
	return nil
}
