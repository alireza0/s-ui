package main

import (
	"log"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata"

	"github.com/alireza0/s-ui/app"
	"github.com/alireza0/s-ui/cmd"
)

func runApp() {
	app := app.NewApp()

	err := app.Init()
	if err != nil {
		log.Fatal(err)
	}

	sigCh := make(chan os.Signal, 1)
	// Catch SIGHUP before Start. Start brings the panel up and only then
	// waits for the core, and Restart App or a backup restore in the panel
	// sends SIGHUP. Uncaught it kills the process, a clean exit to systemd.
	// Caught, it is held in sigCh and restarts the app after Start returns.
	signal.Notify(sigCh, syscall.SIGHUP)

	err = app.Start()
	if err != nil {
		log.Fatal(err)
	}

	// Trap shutdown signals. Not earlier: sigCh has no reader while Start
	// runs, and a stop request must end the process without waiting for it.
	signal.Notify(sigCh, syscall.SIGTERM)
	for {
		sig := <-sigCh

		switch sig {
		case syscall.SIGHUP:
			if err := app.RestartApp(); err != nil {
				// Exit like a failed first start does, so the service manager
				// reports the failure and its log carries the reason, instead
				// of a process that runs without its web server.
				app.Stop()
				log.Fatal("restart failed: ", err)
			}
		default:
			app.Stop()
			return
		}
	}
}

func main() {
	if len(os.Args) < 2 {
		runApp()
		return
	} else {
		cmd.ParseCmd()
	}
}
