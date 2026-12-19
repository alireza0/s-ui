package main

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata"

	"github.com/alireza0/s-ui/app"
	"github.com/alireza0/s-ui/cmd"
	"github.com/alireza0/s-ui/database"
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
			err := restartApp(app)
			// A restored backup can hold settings this host cannot start
			// with: a listen address it does not have, a port in use here.
			// The database it replaced is put back and started instead.
			if err != nil && database.RevertImport() {
				log.Print("restart on the imported database failed: ", err)
				err = restartApp(app)
			}
			if err != nil {
				// Exit like a failed first start does, so the service manager
				// reports the failure and its log carries the reason, instead
				// of a process that runs without its web server.
				app.Stop()
				log.Fatal("restart failed: ", err)
			}
			database.ImportSettled()
		default:
			app.Stop()
			return
		}
	}
}

// restartApp restarts the app, and returns a panic as an error: a stored path
// gin cannot register a route under panics on start.
func restartApp(a *app.APP) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return a.RestartApp()
}

func main() {
	if len(os.Args) < 2 {
		runApp()
		return
	} else {
		cmd.ParseCmd()
	}
}
