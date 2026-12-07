#!/usr/bin/env bash
# orka-extended installer
#   curl -fsSL https://raw.githubusercontent.com/hbarkdul/orka-extended/main/install.sh | bash
#
# Installs `orkaee` plus a short alias (default: `orkx`), then walks you through
# caching your Harbor credentials.
#
# Options (environment variables):
#   ALIAS=name        alias to create next to orkaee (default: orkx; ALIAS=none to skip)
#   INSTALL_DIR=dir   where to install (default: /usr/local/bin if writable, else ~/.local/bin)
#   VERSION=v0.3.0    install a specific release (default: latest)
#   NO_SETUP=1        skip the first-run Harbor setup
# Uninstall:  curl -fsSL .../install.sh | bash -s -- --uninstall
set -euo pipefail

REPO="${ORKAEE_REPO:-hbarkdul/orka-extended}"
ALIAS="${ALIAS:-orkx}"
BIN="orkaee"

say()  { printf '\033[1m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[33mwarning:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

pick_dir() {
  if [ -n "${INSTALL_DIR:-}" ]; then echo "$INSTALL_DIR"; return; fi
  if [ -d /usr/local/bin ] && [ -w /usr/local/bin ]; then echo /usr/local/bin; return; fi
  echo "$HOME/.local/bin"
}

uninstall() {
  local dir; dir="$(pick_dir)"
  for d in "$dir" /usr/local/bin "$HOME/.local/bin"; do
    if [ -e "$d/$BIN" ]; then
      "$d/$BIN" ee logout 2>/dev/null || true
      rm -f "$d/$BIN"
      [ -L "$d/$ALIAS" ] && rm -f "$d/$ALIAS"
      say "removed $d/$BIN and the $ALIAS alias"
    fi
  done
  say "config (~/.config/orkaee) and caches were left in place; delete them if you like"
}

fetch() { curl -fsSL --retry 2 "$1" -o "$2"; }

main() {
  [ "${1:-}" = "--uninstall" ] && { uninstall; exit 0; }

  local os arch
  os="${ORKAEE_INSTALL_OS:-$(uname -s)}"
  arch="${ORKAEE_INSTALL_ARCH:-$(uname -m)}"
  [ "$os" = "Darwin" ] || die "orkaee targets macOS (found $os). Build from source: see the README."
  case "$arch" in
    arm64|aarch64) arch=arm64 ;;
    x86_64|amd64)  arch=amd64 ;;
    *) die "unsupported CPU architecture: $arch" ;;
  esac

  local base="${ORKAEE_RELEASE_BASE:-}"
  if [ -z "$base" ]; then
    if [ -n "${VERSION:-}" ]; then base="https://github.com/$REPO/releases/download/$VERSION"
    else base="https://github.com/$REPO/releases/latest/download"; fi
  fi

  local dir tmp asset
  dir="$(pick_dir)"; asset="$BIN-darwin-$arch"
  tmp="$(mktemp -d)"; TMP_TO_CLEAN="$tmp"; trap 'rm -rf "${TMP_TO_CLEAN:-}"' EXIT
  mkdir -p "$dir" || die "cannot create $dir"
  [ -w "$dir" ] || die "$dir is not writable; re-run with INSTALL_DIR=\$HOME/.local/bin"

  say "Downloading $asset"
  if fetch "$base/$asset" "$tmp/$BIN" 2>/dev/null; then
    if fetch "$base/SHA256SUMS" "$tmp/SHA256SUMS" 2>/dev/null; then
      local want got
      want="$(awk -v a="$asset" '$2==a || $2=="*"a {print $1}' "$tmp/SHA256SUMS")"
      got="$(shasum -a 256 "$tmp/$BIN" | awk '{print $1}')"
      [ -n "$want" ] && [ "$want" = "$got" ] || die "checksum mismatch for $asset (wanted ${want:-none}, got $got)"
      say "Checksum OK"
    else
      warn "no SHA256SUMS published for this release; skipping verification"
    fi
  else
    warn "no release binary found at $base/$asset"
    command -v go >/dev/null 2>&1 || die "no release yet and Go isn't installed. Install Go (brew install go) and re-run, or ask the maintainer to publish a release."
    say "Building from source with $(go version | awk '{print $3}')"
    fetch "https://github.com/$REPO/archive/refs/heads/main.tar.gz" "$tmp/src.tgz"
    mkdir "$tmp/src" && tar -xzf "$tmp/src.tgz" -C "$tmp/src" --strip-components=1
    (cd "$tmp/src" && go build -ldflags "-s -w -X main.version=source" -o "$tmp/$BIN" .)
  fi

  chmod +x "$tmp/$BIN"
  xattr -d com.apple.quarantine "$tmp/$BIN" 2>/dev/null || true
  mv -f "$tmp/$BIN" "$dir/$BIN"
  say "Installed $dir/$BIN"

  if [ "$ALIAS" != "none" ] && [ -n "$ALIAS" ]; then
    if [ -e "$dir/$ALIAS" ] && [ ! -L "$dir/$ALIAS" ]; then
      warn "$dir/$ALIAS already exists and isn't a symlink; not touching it"
    elif command -v "$ALIAS" >/dev/null 2>&1 && [ "$(command -v "$ALIAS")" != "$dir/$ALIAS" ]; then
      warn "'$ALIAS' already resolves to $(command -v "$ALIAS"); not shadowing it (re-run with ALIAS=other)"
    else
      ln -sf "$BIN" "$dir/$ALIAS"
      say "Alias ready: $ALIAS -> $BIN"
    fi
  fi

  case ":$PATH:" in *":$dir:"*) ;; *)
    warn "$dir is not on your PATH. Add this to ~/.zshrc:"
    printf '    export PATH="%s:$PATH"\n' "$dir" ;;
  esac

  "$dir/$BIN" ee version 2>/dev/null | head -2 || true

  if [ -z "${NO_SETUP:-}" ]; then
    if [ -r /dev/tty ]; then
      say "First-run setup: cache your Harbor login (Ctrl-C to skip; run \`$ALIAS ee setup\` any time)"
      "$dir/$BIN" ee setup </dev/tty || warn "setup didn't finish; run \`$ALIAS ee setup\` when ready"
    else
      say "No terminal available. Run \`$ALIAS ee setup\` to cache your Harbor login."
    fi
  fi

  cat <<MSG

Done. Try:
  $ALIAS image list                      # everything in Harbor, with shortnames
  $ALIAS vm deploy -i <shortname>        # deploy by shortname
  $ALIAS ee doctor                       # check everything is wired up
MSG
}

main "$@"
