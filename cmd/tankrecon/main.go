// Command tankrecon runs the tank-stock reconciliation pipeline:
// fleet simulation, daily reconciliation with fault attribution, acceptance
// scoring against hidden ground truth, and the dashboard web server.
package main

import (
	"flag"
	"fmt"
	"os"

	"tankrecon/internal/report"
	"tankrecon/internal/web"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "simulate":
		runSimulate(args)
	case "reconcile":
		runReconcile(args)
	case "acceptance":
		runAcceptance(args)
	case "serve":
		runServe(args)
	case "all":
		runAll(args)
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `tankrecon — 罐存对账与故障判别

用法:
  tankrecon simulate   [-stations N] [-days D] [-data DIR] [-truth DIR]
  tankrecon reconcile  [-data DIR] [-out DIR]
  tankrecon acceptance [-data DIR] [-truth DIR] [-recon DIR] [-out DIR]
  tankrecon serve      [-data DIR] [-recon DIR] [-addr HOST:PORT]
  tankrecon all        [-stations N] [-days D] [-dir ROOT] [-addr HOST:PORT]
`)
}

func runSimulate(args []string) {
	fs := flag.NewFlagSet("simulate", flag.ExitOnError)
	stations := fs.Int("stations", 108, "number of stations")
	days := fs.Int("days", 365, "simulation days")
	dataDir := fs.String("data", "data/production", "production data output dir")
	truthDir := fs.String("truth", "data/truth", "hidden ground-truth output dir")
	_ = fs.Parse(args)
	if err := report.RunSimulation(*stations, *days, *dataDir, *truthDir); err != nil {
		fatal(err)
	}
}

func runReconcile(args []string) {
	fs := flag.NewFlagSet("reconcile", flag.ExitOnError)
	dataDir := fs.String("data", "data/production", "production data dir")
	outDir := fs.String("out", "data/recon", "reconciliation output dir")
	_ = fs.Parse(args)
	if err := report.RunReconciliation(*dataDir, *outDir); err != nil {
		fatal(err)
	}
}

func runAcceptance(args []string) {
	fs := flag.NewFlagSet("acceptance", flag.ExitOnError)
	dataDir := fs.String("data", "data/production", "production data dir")
	truthDir := fs.String("truth", "data/truth", "hidden truth dir")
	reconDir := fs.String("recon", "data/recon", "reconciliation output dir")
	outDir := fs.String("out", "data/report", "acceptance report dir")
	_ = fs.Parse(args)
	if err := report.RunAcceptance(*dataDir, *truthDir, *reconDir, *outDir); err != nil {
		fatal(err)
	}
}

func runServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dataDir := fs.String("data", "data/production", "production data dir")
	reconDir := fs.String("recon", "data/recon", "reconciliation output dir")
	addr := fs.String("addr", ":8080", "listen address")
	_ = fs.Parse(args)
	if err := web.Serve(*dataDir, *reconDir, *addr); err != nil {
		fatal(err)
	}
}

func runAll(args []string) {
	fs := flag.NewFlagSet("all", flag.ExitOnError)
	stations := fs.Int("stations", 108, "number of stations")
	days := fs.Int("days", 365, "simulation days")
	root := fs.String("dir", "data", "root output dir")
	addr := fs.String("addr", ":8080", "listen address for the dashboard")
	serve := fs.Bool("serve", true, "start the web dashboard after the pipeline")
	_ = fs.Parse(args)

	dataDir := *root + "/production"
	truthDir := *root + "/truth"
	reconDir := *root + "/recon"
	reportDir := *root + "/report"

	if err := report.RunSimulation(*stations, *days, dataDir, truthDir); err != nil {
		fatal(err)
	}
	if err := report.RunReconciliation(dataDir, reconDir); err != nil {
		fatal(err)
	}
	if err := report.RunAcceptance(dataDir, truthDir, reconDir, reportDir); err != nil {
		fatal(err)
	}
	if *serve {
		if err := web.Serve(dataDir, reconDir, *addr); err != nil {
			fatal(err)
		}
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "tankrecon:", err)
	os.Exit(1)
}
