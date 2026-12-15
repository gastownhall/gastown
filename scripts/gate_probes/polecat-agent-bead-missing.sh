#!/bin/sh
# GO/NO-GO demo probe for the ga-d6v scope #2 fail-loud hardening
# (polecat capacity degraded-census anomaly rows; ga-zbi residual,
# bundled with hq-1xbt agent-bead routing class).
#
# Scenario: a polecat directory exists but its agent bead is missing from the
# town/hq DB (even after the ID-route Show fallback).
#
#   NO-GO (pre-fix binary): capacity reports recovery_blocked=1 with NO
#     missing_agent_beads anomaly row anywhere — the phantom NEEDS_RECOVERY
#     (cleanup_status=<missing>) is silent (hq-g8ni / ga-zbi class).
#   GO (post-fix binary): capacity.missing_agent_beads lists the polecat
#     agent ID (JSON) and the text status prints a "Degraded census" warning.
#
# Usage: polecat-agent-bead-missing.sh [path-to-gt]   (default: gt on PATH)
# Exit:  0 = GO (hardening active), 1 = NO-GO (pre-fix silent phantom).
set -eu

GT_BIN="${1:-gt}"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# --- synthetic town: rig gastown, polecat dir bobby, NO agent bead anywhere
mkdir -p "$WORK/town/mayor" "$WORK/town/.beads" \
	"$WORK/town/gastown/polecats/bobby" "$WORK/town/settings" "$WORK/bin"
printf '{"name":"probe"}\n' >"$WORK/town/mayor/town.json"
printf '{"version":1,"rigs":{"gastown":{"git_url":"https://example.invalid/gastown.git"}}}\n' \
	>"$WORK/town/mayor/rigs.json"
printf '{"type":"town-settings","version":1,"scheduler":{"max_polecats":2,"batch_size":1}}\n' \
	>"$WORK/town/settings/config.json"

# --- fake bd: every read empty, show = not found (bead truly absent)
cat >"$WORK/bin/bd" <<'EOF'
#!/bin/sh
cmd=""
for arg in "$@"; do
	case "$arg" in
	--*) ;;
	*) cmd="$arg"; break ;;
	esac
done
case "$cmd" in
show)
	printf 'issue not found\n' >&2
	exit 1
	;;
mol | query)
	printf '[]\n'
	exit 0
	;;
list)
	printf '[]\n'
	exit 0
	;;
esac
exit 0
EOF
chmod +x "$WORK/bin/bd"

cd "$WORK/town"

echo "== gt scheduler status --json (synthetic town: polecat dir 'bobby', agent bead missing) =="
json_out="$(PATH="$WORK/bin:$PATH" "$GT_BIN" scheduler status --json 2>/dev/null || true)"
printf '%s\n' "$json_out"
echo
echo "== gt scheduler status (text) =="
PATH="$WORK/bin:$PATH" "$GT_BIN" scheduler status 2>/dev/null || true
echo
echo "== verdict =="
if printf '%s' "$json_out" | grep -q '"missing_agent_beads"'; then
	recovery="$(printf '%s' "$json_out" | sed -n 's/.*"recovery_blocked": \([0-9]*\).*/\1/p' | head -1)"
	echo "GO: degraded-census anomaly row present (missing_agent_beads; recovery_blocked=${recovery:-?}) — ga-d6v scope #2 hardening ACTIVE"
	exit 0
fi
if printf '%s' "$json_out" | grep -q '"recovery_blocked": 1'; then
	echo "NO-GO: recovery_blocked=1 with NO missing_agent_beads row — silent phantom recovery state (pre-fix behavior)"
	exit 1
fi
echo "INCONCLUSIVE: synthetic scenario did not reproduce (check gt binary / fake bd)"
exit 2
