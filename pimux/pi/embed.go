package pi

import "embed"

//go:embed index.ts lib/notify.ts lib/tmux-agent-state.ts
var Files embed.FS
