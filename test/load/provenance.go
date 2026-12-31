package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

// A compare run's versions.json (scripts/compare.sh, versions()) holds what a
// unit's results depend on, split so that a unit is keyed only on what its
// backend's results can depend on:
//
//	common     the harness (a hash of the generator's Go sources with every
//	           module package it imports, the script, the OpenVoxDB
//	           entrypoint and image recipe), the machine, CPU sets, memory
//	           budget and durations
//	vx-muro    a hash of vx-muro's Go sources (every module package
//	           cmd/vx-muro imports) and the image it runs in
//	vx-muro-queued
//	           the same for vx-muro run with command_ack: queued
//	openvoxdb  OpenVoxDB, Java and PostgreSQL versions and image IDs
//	info       the commit and the like, recorded but never compared
//
// A vx-muro unit's key is common + vx-muro, an OpenVoxDB unit's common +
// openvoxdb. Changing vx-muro's server code therefore leaves OpenVoxDB units
// valid; changing anything the generator builds from (internal/wire, say)
// does not, because the generator's own work is in both backends' figures.

// unitPath matches a unit directory relative to the run:
// <profile>-h<hosts>/<backend>/r<k>, or for a ceiling (rate|size)-c-h<hosts>/<backend>/r1.
var unitPath = regexp.MustCompile(`^((rate|size)-)?[abc]-h[0-9]+/(` + strings.Join(backends, "|") + `)/r[0-9]+$`)

// unitKey is the part of a versions.json a backend's unit depends on; nil
// when the file has no such part (written before keys existed).
func unitKey(v map[string]any, backend string) map[string]any {
	c, okC := v["common"]
	b, okB := v[backend]
	if !okC || !okB {
		return nil
	}
	return map[string]any{"common": c, backend: b}
}

// unitMarkers are the files that mark a unit finished: done, failed, or
// stopped or skipped by the machine's guard.
var unitMarkers = []string{"done", "failed", "guarded", "skipped"}

// staleUnits lists the finished units (unitMarkers) of run whose
// versions.json key differs from current's for their backend, or that have
// none, relative to run and sorted. Unfinished units are left to the
// script, which reruns them anyway.
func staleUnits(run string, current []byte) ([]string, error) {
	var cur map[string]any
	if err := json.Unmarshal(current, &cur); err != nil {
		return nil, fmt.Errorf("current versions: %w", err)
	}
	for _, b := range backends {
		if unitKey(cur, b) == nil {
			return nil, fmt.Errorf("current versions: no common or %s part", b)
		}
	}
	var stale []string
	err := filepath.WalkDir(run, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(run, path)
		if err != nil {
			return err
		}
		if !d.IsDir() || !unitPath.MatchString(filepath.ToSlash(rel)) {
			return nil
		}
		if !slices.ContainsFunc(unitMarkers, func(m string) bool { return exists(filepath.Join(path, m)) }) {
			return fs.SkipDir
		}
		backend := filepath.Base(filepath.Dir(path))
		b, err := os.ReadFile(filepath.Join(path, "versions.json"))
		if errors.Is(err, fs.ErrNotExist) {
			stale = append(stale, filepath.ToSlash(rel))
			return fs.SkipDir
		}
		if err != nil {
			return err
		}
		var v map[string]any
		if err := json.Unmarshal(b, &v); err != nil {
			return fmt.Errorf("%s: %w", filepath.Join(rel, "versions.json"), err)
		}
		if k := unitKey(v, backend); k == nil || !reflect.DeepEqual(k, unitKey(cur, backend)) {
			stale = append(stale, filepath.ToSlash(rel))
		}
		return fs.SkipDir
	})
	slices.Sort(stale)
	return stale, err
}

// staleCmd prints a run's stale units, one per line (see staleUnits).
func staleCmd(args []string) error {
	fs := flag.NewFlagSet("stale", flag.ExitOnError)
	run := fs.String("run", "", "compare run directory")
	current := fs.String("current", "", "this invocation's versions.json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *run == "" || *current == "" {
		return errors.New("stale: -run and -current are required")
	}
	b, err := os.ReadFile(*current)
	if err != nil {
		return err
	}
	units, err := staleUnits(*run, b)
	if err != nil {
		return err
	}
	for _, u := range units {
		fmt.Println(u)
	}
	return nil
}
