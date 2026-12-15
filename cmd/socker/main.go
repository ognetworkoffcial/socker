// Socker — docker-compatible container system for rootless VPS.
// Same commands, same flags as docker; everything runs without root:
// proot rootfs isolation, cpulimit CPU quota, memlimit memory watchdog,
// ulimit disk caps and a userspace network relay. Images come from the
// Socker Hub only.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"socker/internal/cli"
	"socker/internal/engine"
	"socker/internal/store"
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "supervisor" {
		os.Exit(runSupervisor(os.Args[2:]))
	}
	if len(os.Args) >= 2 && os.Args[1] == "relay" {
		configPath := ""
		for i, a := range os.Args {
			if a == "--config" && i+1 < len(os.Args) {
				configPath = os.Args[i+1]
			}
		}
		if configPath == "" {
			fmt.Fprintln(os.Stderr, "socker relay: --config FILE required")
			os.Exit(2)
		}
		if err := engine.RunRelay(configPath); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(dispatch(os.Args[1:]))
}

func runSupervisor(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "socker supervisor: container id required")
		return 2
	}
	if err := engine.RunSupervisor(args[0]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

type command struct {
	help string
	fn   func([]string) error
}

func commandTable() map[string]command {
	return map[string]command{
		"pull":    {"Pull a Socker Hub image into the local store", cli.CmdPull},
		"images":  {"List local socker images", cli.CmdImages},
		"rmi":     {"Remove one or more images", cli.CmdRMI},
		"tag":     {"Create a tag referencing an image", cli.CmdTag},
		"save":    {"Save an image to a tar.gz archive", cli.CmdSave},
		"load":    {"Load a socker image from a tar archive", cli.CmdLoad},
		"import":  {"Import a rootfs tar as an image", cli.CmdImport},
		"export":  {"Export a container rootfs as a tar archive", cli.CmdExport},
		"commit":  {"Create an image from a container", cli.CmdCommit},
		"history": {"Show the history of an image", cli.CmdHistory},
		"build":   {"Build an image from a Sockerfile", cli.CmdBuild},
		"push":    {"Publish an image to Socker Hub (admin token)", cli.CmdPush},
		"search":  {"Search the Socker Hub catalog", cli.CmdSearch},
		"login":   {"Store hub publisher credentials", cli.CmdLogin},
		"logout":  {"Remove stored publisher credentials", cli.CmdLogout},
		"run":     {"Create and run a new container", cli.CmdRun},
		"create":  {"Create a new container without starting it", cli.CmdCreate},
		"start":   {"Start one or more stopped containers", cli.CmdStart},
		"ps":      {"List containers", cli.CmdPs},
		"stop":    {"Stop one or more running containers", cli.CmdStop},
		"kill":    {"Kill one or more running containers", cli.CmdKill},
		"restart": {"Restart one or more containers", cli.CmdRestart},
		"pause":   {"Pause all processes in a container", cli.CmdPause},
		"unpause": {"Unpause a paused container", cli.CmdUnpause},
		"rm":      {"Remove one or more containers", cli.CmdRm},
		"rename":  {"Rename a container", cli.CmdRename},
		"update":  {"Update container limits", cli.CmdUpdate},
		"wait":    {"Block until a container stops, print exit code", cli.CmdWait},
		"exec":    {"Run a command in a running container", cli.CmdExec},
		"attach":  {"Attach to a running container", cli.CmdAttach},
		"logs":    {"Fetch container logs", cli.CmdLogs},
		"inspect": {"Inspect containers and images (docker JSON)", cli.CmdInspect},
		"top":     {"Show processes of a container", cli.CmdTop},
		"stats":   {"Live CPU/memory stats of containers", cli.CmdStats},
		"port":    {"List published port mappings", cli.CmdPort},
		"cp":      {"Copy files between host and containers", cli.CmdCp},
		"events":  {"Stream socker events", cli.CmdEvents},
		"df":      {"Show socker disk usage", cli.CmdDF},
		"version": {"Show socker version information", cli.CmdVersion},
		"info":    {"Display system-wide information", cli.CmdInfo},
		"doctor":  {"Verify this VPS can run socker containers", cli.CmdDoctor},
	}
}

func dispatch(args []string) int {
	_ = store.EnsureDirs()
	if len(args) == 0 {
		printMainHelp()
		return 1
	}
	switch args[0] {
	case "-h", "--help", "help":
		printMainHelp()
		return 0
	case "-v", "--version":
		cli.CmdVersion(nil)
		return 0
	case "system":
		if len(args) >= 2 {
			switch args[1] {
			case "prune":
				return status(cli.CmdSystemPrune(args[2:]))
			case "df":
				return status(cli.CmdDF(args[2:]))
			case "events":
				return status(cli.CmdEvents(args[2:]))
			}
		}
		fmt.Println("Usage: socker system [df|events|prune]")
		return 1
	case "container":
		if len(args) >= 2 {
			t := commandTable()
			if c, ok := t[args[1]]; ok {
				return status(c.fn(args[2:]))
			}
		}
		fmt.Println("Usage: socker container [run|create|start|stop|rm|exec|logs|...]")
		return 1
	case "image":
		if len(args) >= 2 {
			t := commandTable()
			if c, ok := t[args[1]]; ok && args[1] != "run" && args[1] != "exec" {
				return status(c.fn(args[2:]))
			}
		}
		fmt.Println("Usage: socker image [pull|images|rmi|tag|save|load|import|build|push|history|prune]")
		return 1
	}
	t := commandTable()
	if c, ok := t[args[0]]; ok {
		return status(c.fn(args[1:]))
	}
	fmt.Fprintf(os.Stderr, "socker: '%s' is not a socker command.\nSee 'socker --help'\n", args[0])
	return 1
}

func status(err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, err.Error())
	return 1
}

func printMainHelp() {
	fmt.Printf(`Usage:  socker [OPTIONS] COMMAND

A docker-compatible container system for rootless VPS (no root, no sudo,
no systemd, no cgroups, no kernel networking). Images come from the Socker
Hub (%s) — never from Docker Hub or any other registry.

Engine
  proot        userspace rootfs isolation (no kernel namespaces needed)
  cpulimit     --cpus quota via SIGSTOP/SIGCONT duty cycling
  memlimit     --memory watchdog (PSS based, OOM kills like docker)
  ulimit -f    --disk per-file caps (RLIMIT_FSIZE) + total usage watchdog
  relay        userspace TCP/UDP port publishing for -p (bind-shim for
               privileged container ports)

Common Commands:
  run          Create and run a new container from an image
  exec         Run a command in a running container
  ps           List containers
  build        Build an image from a Sockerfile
  pull         Download an image from Socker Hub
  push         Publish an image to Socker Hub (admin)
  images       List images
  logs         Fetch the logs of a container
  stop         Stop one or more running containers
  rm           Remove one or more containers
  inspect      Return low-level information on objects

Image Commands:
  tag          Create a tag referencing an image
  rmi          Remove one or more images
  save         Save an image to a tar.gz archive
  load         Load a socker image from a tar archive
  import       Import a rootfs tar as an image
  commit       Create an image from a container
  history      Show the history of an image

Registry Commands:
  search       Search the Socker Hub catalog
  login        Store hub publisher credentials
  logout       Remove stored credentials

Lifecycle Commands:
  create       Create a container without starting it
  start        Start stopped containers
  restart      Restart containers
  kill         Kill containers
  pause        Pause all processes within a container
  unpause      Unpause all paused processes
  attach       Attach to a running container
  wait         Block until one or more containers stop
  rename       Rename a container
  update       Update configuration of containers
  cp           Copy files/folders between a container and the host
  port         List port mappings
  top          Display the running processes of a container
  stats        Display a live stream of container resource usage
  export       Export a container filesystem as a tar archive
  events       Get real time events from the socker engine
  diff         (planned) inspect changes on container filesystems
  info         Display system-wide information
  version      Show socker version information
  doctor       Verify this VPS can run socker containers

Run 'socker COMMAND --help' for more information on a command.
`, store.DefaultRegistry)
	_ = filepath.Join
	_ = strings.TrimSpace
}
