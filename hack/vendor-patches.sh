#!/usr/bin/env bash
# Apply patches to vendored dependencies as part of `make vendor`.
#
# Kubernetes v1.35 (k8s.io/* v0.35) moved ProtoMessage() on generated types
# behind the kubernetes_protomessage_one_more_release build tag; k8s v1.36
# removes the method entirely. Without ProtoMessage(), these types no longer
# satisfy protoiface.MessageV1, so protoMessageV2Of() panics instead of
# returning nil. Returning nil lets the caller fall through to
# LegacyLoadMessageDesc / aberrantLoadMessageDesc, which builds descriptors from
# struct tags — the designed fallback for non-standard proto types.
#
# Only protoMessageV2Of is patched. The identical panic string also appears in
# the exported ProtoMessageV1Of, which must keep panicking loudly, so the
# substitution below is anchored to the protoMessageV2Of function body. The
# script is idempotent (an already-patched tree is a no-op) and never leaves the
# file half-rewritten: the substitution happens on a copy that only replaces the
# original once it is verified.
#
# This runs inside the Docker builder image too, so it must only use tools the
# alpine build stage has: bash, busybox awk/grep/mktemp. No perl.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"

FILE="$REPO_ROOT/vendor/google.golang.org/protobuf/internal/impl/api_export.go"
PANIC='panic(fmt.Sprintf("message %T is neither a v1 or v2 Message", m))'
PATCHED_MARKER='patched by hack/vendor-patches.sh: return nil instead of panicking'

if ! grep -qF "$PATCHED_MARKER" "$FILE"; then
  # Drift guard: expect the panic exactly twice — once in ProtoMessageV1Of
  # (which must keep it) and once in protoMessageV2Of (which we patch).
  count=$(grep -cF "$PANIC" "$FILE" || true)
  if [ "$count" != 2 ]; then
    echo "vendor-patches: expected the panic exactly twice in $FILE, found $count — has google.golang.org/protobuf changed? Update this script." >&2
    exit 1
  fi

  TMP="$(mktemp "$FILE.XXXXXX")"
  trap 'rm -f "$TMP"' EXIT

  awk -v panic="$PANIC" -v marker="$PATCHED_MARKER" '
    index($0, "func (Export) protoMessageV2Of(") { in_fn = 1 }
    in_fn && !done && index($0, panic) {
      print "\t\t// " marker
      print "\t\treturn nil"
      done = 1
      next
    }
    { print }
    END { exit done ? 0 : 1 }
  ' "$FILE" > "$TMP" || {
    echo "vendor-patches: protoMessageV2Of panic not found after its function declaration in $FILE — has google.golang.org/protobuf changed? Update this script." >&2
    exit 1
  }

  # ProtoMessageV1Of must keep its panic (and its use of the fmt import).
  if ! grep -qF "$PANIC" "$TMP"; then
    echo "vendor-patches: expected ProtoMessageV1Of to keep its panic in $FILE — refusing to patch. Update this script." >&2
    exit 1
  fi

  mv "$TMP" "$FILE"
  trap - EXIT
fi
