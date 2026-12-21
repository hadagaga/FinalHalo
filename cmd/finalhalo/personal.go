package main

import (
	"context"
	"errors"
	"github.com/hadagaga/FinalHalo/tui"
	"os"

	"github.com/hadagaga/FinalHalo/internal/agent"
	"github.com/hadagaga/FinalHalo/internal/config"
	"github.com/hadagaga/FinalHalo/internal/store"
)

// fill 由安装向导提供。返回错误即取消，不创建新库。
func withPersonal(ctx context.Context, file, passphrase string, fill func(*config.Config) error, execute func(*agent.Agent, *store.Store) error) error {
	path, err := config.PersonalPath()
	if err != nil {
		return err
	}
	_, err = os.Stat(path)
	fresh := errors.Is(err, os.ErrNotExist)
	if err != nil && !fresh {
		return err
	}
	var db *store.Store
	var body string
	var installed bool
	if !fresh {
		db, err = store.OpenPersonal(path, passphrase, false)
		if err != nil {
			return &unlockError{err}
		}
		defer db.Close()
		body, installed, err = db.Settings(ctx)
		if err != nil {
			return err
		}
	}
	if installed && file != "" {
		return errors.New("已安装，--config 仅用于首次安装")
	}
	if !installed {
		if file == "" && fill == nil {
			return errors.New("尚未安装，请使用 --config 指定安装文件")
		}
		draft, err := config.Draft(file)
		if err != nil {
			return err
		}
		if fill != nil {
			if err = fill(&draft); err != nil {
				return err
			}
		}
		body, err = draft.InstallText(path)
		if err != nil {
			return err
		}
		if err = agent.ExplorationFromConfig(draft.Exploration.WithDefaults()).Limits.Validate(); err != nil {
			return err
		}
	}
	cfg, err := config.PersonalConfig(body, path)
	if err != nil {
		return err
	}
	if err = agent.ExplorationFromConfig(cfg.Exploration).Limits.Validate(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if fresh {
		db, err = store.OpenPersonal(path, passphrase, true)
		if err != nil {
			return err
		}
		defer db.Close()
	}
	if !installed {
		if err = db.InstallSettings(ctx, body); err != nil {
			return err
		}
	}
	return startAgent(cfg, db, execute)
}

// Only opening an existing database can request another passphrase.
type unlockError struct{ error }

func runPersonalUI(ctx context.Context, file string, execute func(*agent.Agent, *store.Store) error) error {
	path, err := config.PersonalPath()
	if err != nil {
		return err
	}
	retry := false
	for {
		pass := ""
		if os.Getenv("FINALHALO_DB_KEY") == "" {
			pass, err = tui.ReadPassphrase(ctx, retry)
			if err != nil {
				return err
			}
		}
		err = withPersonal(ctx, file, pass, func(d *config.Config) error {
			return tui.Install(ctx, d, path, pass)
		}, execute)
		if _, failed := err.(*unlockError); !failed || pass == "" {
			return err
		}
		retry = true
	}
}
