package install

import (
	"fmt"

	"github.com/norvexlabs/stowage/internal/tune"
	"github.com/norvexlabs/stowage/internal/ui"
)

// printServices prints the stack's services, then those down (printDown). Plain, a line each: the
// service, its state (its health) and its image in fixed columns; styled, a table with a header,
// a state coloured by how the service fares.
func printServices(pr ui.Printer, list []Service) error {
	if !pr.On {
		for _, s := range list {
			fmt.Fprintf(pr.W, "%-20s %-22s %s\n", s.Service, serviceState(s), s.Image)
		}
	} else {
		rows := make([][]string, len(list))
		for i, s := range list {
			state := serviceState(s)
			switch {
			case s.Down() || s.Health == "unhealthy":
				state = pr.Error(state)
			case s.State == "running" && (s.Health == "" || s.Health == "healthy"):
				state = pr.OK(state)
			case s.State == "exited":
				state = pr.Dim(state) // a one-shot that finished: Down tells the others
			default:
				state = pr.Warn(state)
			}
			rows[i] = []string{s.Service, state, s.Image}
		}
		if err := pr.Table([]string{"SERVICE", "STATE", "IMAGE"}, rows); err != nil {
			return err
		}
	}
	printDown(pr, list)
	return nil
}

// serviceState is s's state, and its health when it has one.
func serviceState(s Service) string {
	if s.Health != "" {
		return s.State + " (" + s.Health + ")"
	}
	return s.State
}

// printDown prints a line for each service down (downOnes), and why.
func printDown(pr ui.Printer, list []Service) {
	for _, s := range downOnes(list) {
		fmt.Fprintf(pr.W, "%s %s %s\n", pr.Error("down:"), s.Service, s.Why())
	}
}

// printTune prints tune's report of items: plain, tune.Print's table; styled, a table with a
// header, each state coloured.
func printTune(pr ui.Printer, items []tune.Item) error {
	if !pr.On {
		return tune.Print(pr.W, items)
	}
	rows := make([][]string, len(items))
	for i, it := range items {
		state := string(it.State)
		switch it.State {
		case tune.OK:
			state = pr.OK(state)
		case tune.Differs:
			state = pr.Warn(state)
		default:
			state = pr.Dim(state)
		}
		rows[i] = []string{state, it.Kind + " " + it.Name, it.Value()}
	}
	return pr.Table([]string{"STATE", "SETTING", "VALUE"}, rows)
}
