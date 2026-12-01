package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	os.Exit(command(os.Args[1:], os.Stdout, os.Stderr))
}

func command(args []string, stdout, stderr io.Writer) int {
	if err := run(args, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, "ckgen:", err)
		return 1
	}
	return 0
}

func run(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("ckgen", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", ".", "package directory")
	out := flags.String("out", "", "output file (default ckgen_gen.go in the package directory)")
	check := flags.Bool("check", false, "check for drift without writing")
	tags := flags.String("tags", "", "build tags passed to go list")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "Usage: ckgen [flags]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(flags.Args(), " "))
	}
	pkgdir, err := filepath.Abs(*dir)
	if err != nil {
		return err
	}
	output := *out
	switch {
	case output == "":
		output = filepath.Join(pkgdir, "ckgen_gen.go")
	case !filepath.IsAbs(output) && !strings.ContainsRune(output, filepath.Separator) && filepath.Base(output) == output:
		output = filepath.Join(pkgdir, output)
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return err
	}
	return generateFile(pkgdir, output, *tags, *check)
}
