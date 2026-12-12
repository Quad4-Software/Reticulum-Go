#!/bin/sh
# Create a Python venv in the workspace and pip install packages. Expose bin on PATH for later steps.
# Usage: setup-venv-pip.sh <pip_package> [more packages...]
set -eu

WS="${GITHUB_WORKSPACE:-.}"
cd "$WS" || exit 1

python_bin() {
	if command -v python3 >/dev/null 2>&1; then
		echo python3
	elif command -v python >/dev/null 2>&1; then
		echo python
	else
		echo "setup-venv-pip: python not found" >&2
		return 1
	fi
}

venv_activate() {
	case "$(uname -s)" in
	MINGW* | MSYS* | CYGWIN*)
		echo ".venv/Scripts/activate"
		;;
	*)
		echo ".venv/bin/activate"
		;;
	esac
}

venv_bin_dir() {
	case "$(uname -s)" in
	MINGW* | MSYS* | CYGWIN*)
		echo "$WS/.venv/Scripts"
		;;
	*)
		echo "$WS/.venv/bin"
		;;
	esac
}

PYTHON="$(python_bin)"
ACTIVATE="$(venv_activate)"
BINDIR="$(venv_bin_dir)"

if "$PYTHON" -m venv .venv 2>/dev/null && [ -x "$BINDIR/pip" ]; then
	# shellcheck disable=SC1090
	. "$ACTIVATE"
	"$PYTHON" -m pip install --upgrade pip
	"$PYTHON" -m pip install "$@"
	deactivate
else
	# No usable venv: minimal containers ship an externally managed Python
	# (PEP 668) without ensurepip. Fall back to a user-site install, adding
	# --break-system-packages only when the environment actually requires it
	# so older pip versions without the flag keep working.
	rm -rf .venv
	PIPFLAGS=""
	if "$PYTHON" -c 'import os,sysconfig,sys; sys.exit(0 if os.path.exists(os.path.join(sysconfig.get_path("stdlib"), "EXTERNALLY-MANAGED")) else 1)' 2>/dev/null; then
		PIPFLAGS="--break-system-packages"
	fi
	# shellcheck disable=SC2086
	"$PYTHON" -m pip install --user $PIPFLAGS "$@"
	BINDIR="$("$PYTHON" -m site --user-base)/bin"
	case "$(uname -s)" in
	MINGW* | MSYS* | CYGWIN*)
		BINDIR="$("$PYTHON" -m site --user-base)/Scripts"
		;;
	esac
fi

if [ -n "${GITHUB_PATH:-}" ]; then
	echo "$BINDIR" >> "$GITHUB_PATH"
fi
