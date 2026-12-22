package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"baton/internal/config"
	"baton/internal/projects"
	"baton/internal/satellite"
	"baton/internal/state"
)

// env bundles what most commands need.
type env struct {
	cfg config.Config
	db  *state.DB
}

func openEnv() (*env, error) {
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return nil, err
	}
	db, err := state.Open(cfg.StatePath())
	if err != nil {
		return nil, err
	}
	// Stored profile values follow work_profile_name: rewritten only when the file sets it and it differs
	// from the name they were written under (a no-op for an installation that never renames its
	// profile). A database that predates the key, or whose marker names another profile, is refused
	// unless the file sets it: guessing which projects are work could show them to a third party.
	explicit := strings.TrimSpace(cfg.WorkProfileName) != ""
	renamed, err := satellite.ApplyWorkProfile(db, cfg.WorkProfile(), explicit)
	if err != nil {
		_ = db.Close()
		var up *satellite.UpgradeRequiredError
		if errors.As(err, &up) {
			return nil, upgradeRequired(up)
		}
		return nil, fmt.Errorf("work profile %q: %w", cfg.WorkProfile(), err)
	}
	if renamed {
		slog.Info("work profile renamed in the stored data", "to", cfg.WorkProfile())
	}
	return &env{cfg: cfg, db: db}, nil
}

// openEnvNoMigrate is openEnv without applying migrations (see state.OpenNoMigrate).
func openEnvNoMigrate() (*env, error) {
	cfg, err := config.Load(config.DefaultPath())
	if err != nil {
		return nil, err
	}
	db, err := state.OpenNoMigrate(cfg.StatePath())
	if err != nil {
		return nil, err
	}
	return &env{cfg: cfg, db: db}, nil
}

func (e *env) close() { _ = e.db.Close() }

// currentProject resolves name/id, or the project containing the working directory.
func (e *env) currentProject(name string) (projects.Project, error) {
	if name != "" {
		return projects.Get(e.db, name)
	}
	wd, err := os.Getwd()
	if err != nil {
		return projects.Project{}, fmt.Errorf("getwd: %w", err)
	}
	if p, ok := projects.ForPath(e.db, wd); ok {
		return p, nil
	}
	return projects.Project{}, fmt.Errorf("no baton project contains %s (run `baton scan`, or pass --project)", wd)
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "baton:", err)
	return 1
}
