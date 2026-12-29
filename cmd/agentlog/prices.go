package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/prices"
)

// updatePrices downloads the prices once a day. Without them the backup is still complete, so a
// failure is only printed.
func updatePrices(ctx context.Context, c *config.Config, quiet bool) {
	if c.PriceUpdateDisabled() {
		return
	}
	n, err := prices.Update(ctx, config.StateDir(), false)
	if err != nil {
		fmt.Printf("%s prices: not updated: %v\n", stamp(), err)
	} else if n > 0 || !quiet {
		fmt.Printf("%s prices: %d changed\n", stamp(), n)
	}
}

func cmdPrices(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("prices", flag.ExitOnError)
	update := fs.Bool("update", false, "download the prices now")
	names := parseInterspersed(fs, args)
	if *update {
		n, err := prices.Update(ctx, config.StateDir(), true)
		if err != nil {
			return err
		}
		fmt.Printf("%d prices changed\n", n)
	}
	h, err := prices.Load(config.StateDir())
	if err != nil {
		return err
	}
	if len(names) == 0 {
		if !*update {
			fmt.Printf("prices of %d models up to %s. Name a model to see its prices, or a part of a name.\n", len(h.Models), h.Through)
		}
		return nil
	}
	var models []string
	for m := range h.Models {
		if slices.ContainsFunc(names, func(n string) bool { return strings.Contains(m, prices.Name(n)) }) {
			models = append(models, m)
		}
	}
	if len(models) == 0 {
		return fmt.Errorf("no price is known for %s", strings.Join(names, ", "))
	}
	slices.Sort(models)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "MODEL\tSINCE\tKIND\tINPUT\tOUTPUT\tCACHE READ\tCACHE WRITE\tWRITE 1H")
	line := func(m, from, kind string, r prices.Rates) {
		fmt.Fprintf(w, "%s\t%s\t%s", m, from, kind)
		for _, v := range r {
			if v < 0 {
				fmt.Fprint(w, "\t-")
			} else {
				fmt.Fprintf(w, "\t$%g", v)
			}
		}
		fmt.Fprintln(w)
	}
	for _, m := range models {
		for _, e := range h.Models[m] {
			line(m, e.From, "standard", e.Price.Rates)
			if p := e.Price.Priority; p != nil {
				line("", "", "priority", *p)
			}
			for _, l := range e.Price.Long {
				line("", "", fmt.Sprintf("over %dk", l.From/1000), l.Rates)
				if l.Priority != nil {
					line("", "", fmt.Sprintf("over %dk, priority", l.From/1000), *l.Priority)
				}
			}
		}
	}
	w.Flush()
	fmt.Println("Dollars for a million tokens. A price holds from the first day on which it was seen.")
	return nil
}
