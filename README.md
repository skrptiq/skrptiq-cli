# skrptiq

Personalised AI agents in your terminal. A single Go binary that gives you the
same execution engine as the skrptiq desktop app — workflows, profiles, MCP
tools — with a readline REPL and Unix pipe support.

## Quick Start

```sh
# Install — download the binary for your platform (see Install below for
# other platforms and checksum verification)
curl -fsSL -o skrptiq \
  https://github.com/skrptiq/skrptiq-cli/releases/latest/download/skrptiq-darwin-arm64
chmod +x skrptiq && sudo mv skrptiq /usr/local/bin/

# Launch the interactive session
skrptiq

# Or run commands directly
skrptiq list workflows            # See what's available
skrptiq run "Blog Post Pipeline"  # Execute a workflow
skrptiq hub search "blog"         # Browse community skrpts
```

Inside the interactive session, type naturally to chat with your AI team or use
`/commands`:

```
> Write a product description for the new feature
> /run Blog Post Pipeline
> /hub search seo
> /help
```

## Install

**There is no one-line installer yet.** Download the binary for your platform
from the [latest release](https://github.com/skrptiq/skrptiq-cli/releases/latest):

| Platform | Asset |
|----------|-------|
| macOS (Apple silicon) | `skrptiq-darwin-arm64` |
| Linux (x86-64) | `skrptiq-linux-amd64` |
| Linux (arm64) | `skrptiq-linux-arm64` |
| Windows (x86-64) | `skrptiq-windows-amd64.exe` |

```sh
# Pick the asset for your platform
ASSET=skrptiq-darwin-arm64

curl -fsSL -o skrptiq \
  "https://github.com/skrptiq/skrptiq-cli/releases/latest/download/$ASSET"

# Verify the published checksum before running it
curl -fsSL -o skrptiq.sha256 \
  "https://github.com/skrptiq/skrptiq-cli/releases/latest/download/$ASSET.sha256"
shasum -a 256 skrptiq            # compare with the value in skrptiq.sha256

chmod +x skrptiq
sudo mv skrptiq /usr/local/bin/  # or anywhere on your PATH
```

Every release publishes a `.sha256` alongside each binary. Checking it is worth
the one extra command.

**`go install` does not work, and will not until the engine is published.** The
module declares `replace github.com/skrptiq/engine => ../skrptiq-app/engine`, and
Go refuses to install a module whose `go.mod` carries a replace directive:

```
The go.mod file for the module providing named packages contains one or
more replace directives. It must not contain directives that would cause
it to be interpreted differently than if it were the main module.
```

**Building from source needs the execution engine, which is not public.** The
engine lives in a private repository and is resolved through the relative
`replace` above, so a clone of this repository alone cannot build:

```
github.com/skrptiq/engine: replacement directory ../skrptiq-app/engine does not exist
```

If you have access to the engine, check it out as a sibling directory
(`../skrptiq-app`) and `go build -o skrptiq .` works as usual.

## Usage

```
skrptiq                     Launch interactive session
skrptiq <command> [args]    Run a command directly
```

### Commands

| Command | Description |
|---------|-------------|
| `run <workflow>` | Execute a workflow (`--input k=v`, `--json`, `--yes`) |
| `list [type]` | List nodes — workflows, skills, prompts, etc. (`--tag`, `--json`) |
| `show <name>` | Display node content and metadata |
| `hub list\|search\|import\|update` | Browse and import community skrpts |
| `scan <path>` | Parse and validate a directory |
| `help` | Show help |
| `version` | Print version |

### Pipe support

skrptiq reads stdin when a workflow input uses `value=-`:

```sh
echo "rough draft" | skrptiq run "Edit" --input content=-
cat notes.md | skrptiq run "Summarise" --input text=-
```

### Interactive commands

Once inside the session, run `/help` for the full command reference. Key
commands:

- `/chat` — talk to your AI team
- `/run <name>` — execute a workflow
- `/list`, `/show`, `/search` — browse your library
- `/hub search <query>` — find community skrpts
- `/profile use <name>` — switch voice profile
- `/dials set <dial> <value>` — adjust persona

## Requirements

- macOS, Linux, or Windows
- The skrptiq desktop app, for a shared library — skrptiq reads the database the
  app writes (`engine.db` inside the app's data directory):

  | Platform | Database |
  |----------|----------|
  | macOS | `~/Library/Application Support/skrptiq/data/engine.db` |
  | Linux | `~/.config/skrptiq/data/engine.db` |
  | Windows | `%APPDATA%\skrptiq\data\engine.db` |

  Without the app, skrptiq uses its own database at `~/.skrptiq/skrptiq.db` and
  says so on startup — the two are separate stores. `--db-path` overrides both.
- At least one AI provider configured (Anthropic, OpenAI, or Gemini)

## Licence

Proprietary. See [skrptiq.ai/terms](https://skrptiq.ai/terms).
