// BasaltOS control service.
//
//	basalt daemon    the service that owns the machine: web UI, API, game servers
//	basalt console   the status screen shown on the attached monitor
//	basalt install   the installer, which only runs from the installer USB stick
//	basalt relay     BasaltOS Relay, on a rented server (see deploy/relay)
package main

import (
	"fmt"
	"log"
	"os"
)

var version = "0.1.0-dev"

func main() {
	log.SetFlags(0)
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "daemon":
		err = runDaemon(loadConfig())
	case "console":
		err = runConsole(loadConfig())
	case "install":
		err = runInstaller()
	case "relay":
		err = runRelay(os.Args[2:])
	case "update-sign":
		err = runUpdateSign(os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintln(os.Stderr, "usage: basalt daemon|console|install|relay|update-sign|version")
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}
