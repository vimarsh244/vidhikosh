package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/vimarsh244/vidhikosh/internal/config"
	"github.com/vimarsh244/vidhikosh/internal/httpx"
	"github.com/vimarsh244/vidhikosh/internal/settings"
	"github.com/vimarsh244/vidhikosh/internal/sources"
)

// live runs one source against the real site and prints what it finds. It
// stores nothing.
func live(args []string) error {
	fs := flag.NewFlagSet("live", flag.ExitOnError)
	n := fs.Int("n", 5, "items to print")
	fetch := fs.Int("fetch", 1, "items to download")
	back := fs.String("backfill", "", "walk one chunk of history from this date to today")
	conf := fs.String("config", "", "source settings, for example courts=24_17")
	cursor := fs.String("cursor", "", "cursor to start from")
	fs.Parse(args)
	if fs.NArg() != 1 {
		for _, s := range sources.All() {
			fmt.Printf("%-18s %s\n", s.Info().Key, s.Info().Name)
		}
		return errors.New("usage: vidhikosh live [-n 5] [-fetch 1] [-backfill 2024-01-01] SOURCE")
	}
	s, ok := sources.Get(fs.Arg(0))
	if !ok {
		return fmt.Errorf("no source %q", fs.Arg(0))
	}
	c, err := httpx.New(httpx.Options{UserAgent: config.DefaultUserAgent, Delay: s.Info().Delay})
	if err != nil {
		return err
	}
	st := settings.New(nil, "live")
	e := &sources.Env{Client: c, Log: slog.New(slog.NewTextHandler(os.Stderr, nil)), Config: map[string]string{}, Get: st.Get, Now: time.Now}
	if k, v, ok := strings.Cut(*conf, "="); ok {
		e.Config[k] = v
	}
	ctx := context.Background()
	start := time.Now()
	if t, ok := s.(sources.Tables); ok {
		d, err := t.LoadTables(ctx, e)
		if err != nil {
			return err
		}
		fmt.Printf("HSN/SAC rows %d, rate rows %d, in %s\n", len(d.HSN), len(d.Rates), time.Since(start).Round(time.Millisecond))
		return nil
	}
	if ps, ok := s.(sources.ProvisionSource); ok {
		n, words := map[string]int{}, 0
		next, err := ps.LoadProvisions(ctx, e, *cursor, func(a sources.ActText, p sources.Provision) error {
			if n[a.Slug]++; n[a.Slug] == 1 {
				fmt.Printf("%s %s %s: %.120q\n", a.Short, p.Number, p.Heading, p.Body)
			}
			words += len(p.Body)
			return nil
		})
		fmt.Println(n, words, "characters in", time.Since(start).Round(time.Second), "next cursor:", next, "error:", err)
		return err
	}
	var items []sources.Item
	found := 0
	emit := func(it sources.Item) error {
		found++
		if len(items) < 400 {
			items = append(items, it)
		}
		return nil
	}
	var next string
	if *back != "" {
		b, ok := s.(sources.Backfiller)
		if !ok {
			return errors.New("this source has no history to walk")
		}
		var done bool
		next, done, err = b.Backfill(ctx, e, *back, time.Now().Format("2006-01-02"), *cursor, emit)
		fmt.Println("done:", done)
	} else {
		next, err = s.Discover(ctx, e, *cursor, emit)
	}
	fmt.Printf("found %d in %s, next cursor %.80q, error: %v\n", found, time.Since(start).Round(time.Millisecond), next, err)
	for i, it := range items {
		if i >= *n {
			break
		}
		fmt.Printf("- %s | %s | %s | %s | %s | files %d%s\n", it.SourceID, it.Kind, it.IssuedOn, it.Number, it.Title, len(it.Files), map[bool]string{true: " (details only)"}[it.ListOnly])
	}
	for i := 0; i < *fetch && len(items) > 0; {
		it := items[0]
		items = items[1:]
		if it.ListOnly || it.Human {
			continue
		}
		i++
		raw, err := s.Fetch(ctx, e, it)
		if err != nil {
			fmt.Printf("fetch %s: %v\n", it.SourceID, err)
			continue
		}
		for _, f := range raw.Files {
			fmt.Printf("fetched %s: %s, %d bytes, %s\n", it.SourceID, f.Mime, len(f.Body), f.URL)
		}
	}
	return nil
}
