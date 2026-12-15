package observability

import (
	"context"
	"log/slog"
	"sync"
)

// MaxUnknownNames is how many distinct unknown model names are WARNed before the
// cap.
const MaxUnknownNames = 64

// UnknownNames bounds the unknown-name WARN class. It
// keeps a process-local set of at most MaxUnknownNames distinct validated names;
// each new name in the set is WARNed once, the first name past the cap emits one
// `warn_unknown_name_cap`, and later names are not WARNed. The count of 404s the
// cap suppressed is returned to the caller, which puts it on the request record
// (`unknown_names_untracked`), so the WARN volume stays bounded while the loss is
// still counted.
type UnknownNames struct {
	mu        sync.Mutex
	seen      map[string]struct{}
	capWarned bool
	untracked int
}

// NewUnknownNames returns an empty tracker.
func NewUnknownNames() *UnknownNames {
	return &UnknownNames{seen: make(map[string]struct{}, MaxUnknownNames)}
}

// Note records one unknown-name 404 for name (bounded for logging first) and
// returns the running count of 404s whose WARN the cap suppressed. aliasFile is
// the alias table path the name was looked up in.
func (u *UnknownNames) Note(ctx context.Context, logger *slog.Logger, name, aliasFile string) int {
	name = SanitizeRequestedModel(name)
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, ok := u.seen[name]; ok {
		return u.untracked
	}
	if len(u.seen) < MaxUnknownNames {
		u.seen[name] = struct{}{}
		if logger != nil {
			logger.LogAttrs(ctx, slog.LevelWarn, EventWarnUnknownName,
				slog.String("event", EventWarnUnknownName),
				slog.Int("log_schema", LogSchema),
				slog.String("requested_model", name),
				slog.String("alias_file", aliasFile),
			)
		}
		return u.untracked
	}
	u.untracked++
	if !u.capWarned {
		u.capWarned = true
		if logger != nil {
			logger.LogAttrs(ctx, slog.LevelWarn, EventWarnUnknownNameCap,
				slog.String("event", EventWarnUnknownNameCap),
				slog.Int("log_schema", LogSchema),
				slog.Int("distinct_names_warned", MaxUnknownNames),
			)
		}
	}
	return u.untracked
}
