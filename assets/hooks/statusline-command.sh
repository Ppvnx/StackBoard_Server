#!/bin/sh
# pi has no statusline: hooks/pi-extension.mjs `statusLines` draws this bar as its footer — keep it in step too.

# Cost: this runs for every live session on every conversation update (~0.84
# renders/s across a 7-session fleet). It used to exec 29 processes a render —
# 12 jq, 3 cat, 3 bc, 3 awk, 2 shasum (a perl script, ~17 ms each), 2 mkdir,
# sed, grep, head, perl — ~170 ms wall, ~13% of a core fleet-wide. Now the
# common render execs two, jq and the clipping perl (~30 ms). Every shortcut
# below has a guard that hands the odd input (a tool missing, a value no
# integer can stand in for) back to the original command, so the bytes printed,
# reported and left in $TMPDIR never change.
nl='
'
have() { command -v "$1" >/dev/null 2>&1; }

# stdin as $(cat) reads it — every byte but NULs, trailing newlines stripped —
# with read instead of a cat process. read stops at a NUL, so the rest of the
# stream (if any) still goes through cat.
if have cat; then
  IFS= read -r -d '' input && input="$input$(cat)"
  while :; do
    case "$input" in
      *"$nl") input="${input%"$nl"}" ;;
      *) break ;;
    esac
  done
else
  input=$(cat)
fi

# Every stdin field the bar reads, in ONE jq pass instead of one jq each (~6 ms a
# spawn). Each name below is read through `field NAME`, which takes the fast
# pass's value, or — when the fast pass failed — runs `jq -r "$F_NAME"` on its
# own exactly as before, so invalid JSON, two documents, a non-scalar field or a
# NUL still produce the old output and the old stderr, in the old order. `out`
# reproduces `$(jq -r F)`: strings raw, anything else as JSON, one per line, the
# trailing newlines `$(…)` strips stripped.
F_model_display='.model.display_name // empty'
F_model_id='.model.id // empty'
F_is_agy='if .product == "antigravity" or .conversation_id then "true" else "false" end'
F_effort='.effort.level // .model.effort // .effort // empty'
F_perm='.permissions.defaultMode // empty'
F_used='.context_window.used_percentage // empty'
F_window='.context_window.context_window_size // empty'
F_tot_in='.context_window.total_input_tokens // empty'
F_terminal_width='.terminal_width // empty'
F_cwd='.workspace.current_dir // .cwd // empty'
F_current_dir='.workspace.current_dir // .cwd // ""'
F_added_dirs='(.workspace.added_dirs // []) | .[]'
field() {
  if [ -n "$fast" ]; then
    eval "$1=\$f_$1"
  else
    eval "field_val=\$(echo \"\$input\" | jq -r \"\$F_$1\")"
    eval "$1=\$field_val"
  fi
}

# Bedrock inference-profile ARNs aren't human-readable, and on resume Claude
# sometimes populates display_name with the raw (or truncated) ARN baked into
# the jsonl. Resolve via the StackBoard settings file first — each provider's
# .env pairs each ARN with its friendly name. We scan every provider because
# at this point we don't know which one spawned this session.
SB_SETTINGS="${STACKBOARD_SETTINGS:-$HOME/.stackboard/settings.json}"
BEDROCK_JQ='
    [ .providers[]?.env // {} ]
    | map(
        if   .ANTHROPIC_DEFAULT_OPUS_MODEL   == $id then (.ANTHROPIC_DEFAULT_OPUS_MODEL_NAME   // "Opus")
        elif .ANTHROPIC_DEFAULT_SONNET_MODEL == $id then (.ANTHROPIC_DEFAULT_SONNET_MODEL_NAME // "Sonnet")
        elif .ANTHROPIC_DEFAULT_HAIKU_MODEL  == $id then (.ANTHROPIC_DEFAULT_HAIKU_MODEL_NAME  // "Haiku")
        else "" end
      )
    | map(select(. != ""))
    | first // ""
  '

# The fast pass folds the settings lookup in too (--rawfile + fromjson); a
# settings file fromjson won't take as exactly one document, or a lookup that
# errors, sets bedrock_fb and the old standalone jq runs instead.
fast_prog='def out(f): [f]
  | if map(select(type == "object" or type == "array")) | length > 0 then error("nonscalar") else . end
  | map(if type == "string" then . else tojson end) | join("\n")
  | until(endswith("\n") | not; .[:-1])
  | if (explode | map(select(. == 0)) | length) > 0 then error("nul") else . end;
[inputs] | if length != 1 then error("docs") else .[0] end | ('
for n in model_display model_id is_agy effort perm used window tot_in terminal_width cwd current_dir added_dirs; do
  eval "f=\$F_$n"
  fast_prog="$fast_prog
  (\"f_$n=\" + (out($f) | @sh)),"
done
fast_prog="$fast_prog"'
  (out(.model.id // empty) as $id
    | if $id == "" or $has_sbs != "1" then "f_bedrock_name="
      else try ("f_bedrock_name=" + (out($sbs | fromjson | '"$BEDROCK_JQ"') | @sh)) catch "bedrock_fb=1" end))'
if [ -f "$SB_SETTINGS" ]; then
  fast=$(echo "$input" | jq -nr --arg has_sbs 1 --rawfile sbs "$SB_SETTINGS" "$fast_prog" 2>/dev/null)
else
  fast=$(echo "$input" | jq -nr --arg has_sbs 0 --arg sbs "" "$fast_prog" 2>/dev/null)
fi
[ $? -eq 0 ] && [ -n "$fast" ] && eval "$fast" || fast=""

field model_display
field model_id

bedrock_name=""
if [ -n "$fast" ] && [ "$bedrock_fb" != 1 ]; then
  bedrock_name="$f_bedrock_name"
elif [ -n "$model_id" ] && [ -f "$SB_SETTINGS" ]; then
  bedrock_name=$(jq -r --arg id "$model_id" "$BEDROCK_JQ" "$SB_SETTINGS" 2>/dev/null)
fi

if [ -n "$bedrock_name" ]; then
  model="$bedrock_name"
elif [ -n "$model_display" ]; then
  model="$model_display"
else
  model="${model_id:-unknown}"
fi

# Detect agy (Antigravity CLI) vs Claude Code
field is_agy
if [ "$is_agy" = "true" ]; then
  line_indent="  "
else
  line_indent=""
fi

# Clean model name for display: if it ends with " (High)", " (Low)", " (Medium)", strip it so @effort@1M isn't redundant
# Done with `case` (no sed spawn) when that is provably the same: a model sed
# would see as one line, that `echo` passes through untouched (no leading dash,
# no backslash), and whose "( … )" tail is plain ASCII, so sed's case-folding
# (/I) can't match a letter [Hh] doesn't. Anything else still goes to sed.
sed_model() { model=$(echo "$model" | sed -E 's/ \((High|Medium|Low)\)$//I'); }
if ! have sed; then
  sed_model
else
  case "$model" in
    *"$nl"*|-*|*\\*) sed_model ;;
    *' ('*')')
      tag="${model##* (}"
      tag="${tag%)}"
      case "$tag" in
        [Hh][Ii][Gg][Hh]|[Mm][Ee][Dd][Ii][Uu][Mm]|[Ll][Oo][Ww]) model="${model% (*}" ;;
        *[!abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789\ .]*) sed_model ;;
      esac
      ;;
  esac
fi

field effort
field perm
if [ "$is_agy" = "true" ] && [ -z "$perm" ]; then
  # agy runs in dangerously-skip-permissions mode in StackBoard
  perm="bypassPermissions"
fi
field used
field window
if [ -z "$used" ] || [ "$used" = "0" ]; then
  # ponytail: this awk stays — it only runs before the first reply has a
  # used_percentage, and matching its double "%.2f" in integers buys nothing.
  field tot_in
  if [ -n "$tot_in" ] && [ "$tot_in" -gt 0 ] 2>/dev/null && [ -n "$window" ] && [ "$window" -gt 0 ] 2>/dev/null; then
    used=$(awk -v t="$tot_in" -v w="$window" 'BEGIN { printf "%.2f", (t / w) * 100 }' 2>/dev/null)
  fi
fi

# Terminal width (Claude Code exports COLUMNS/LINES for the statusline since
# v2.1.153; agy sends terminal_width in stdin JSON). We size the context bar to
# it and hard-clip every line to it at the end so the statusline can't spill past
# the session's terminal box.
cols="$COLUMNS"
if [ -z "$cols" ]; then
  field terminal_width
  cols="$terminal_width"
fi
if [ -z "$cols" ]; then
  cols=$( (stty size <"/dev/tty") 2>/dev/null | awk '{print $2}' )
fi
case "$cols" in *[!0-9]*|'') cols=80 ;; esac
[ "$cols" -lt 20 ] && cols=20

# Claude indents every statusline line by 2 chars and reserves 1 column on the
# right for its own truncation ellipsis, so our usable width is (cols − 3).
# Without this Claude appends "…" to a line that exactly fills (cols − 2).
cols=$((cols - 3))

# Report context usage (tokens) to StackBoard so the board can warn when a
# session is filling up. Tokens = used_percentage × context_window_size — both
# come straight from Claude Code, so this tracks the TUI's own context bar. The
# statusline re-renders far more often than the context moves, so we debounce on
# the token count rounded to the nearest 1k (per-cwd state file) and fire the
# curl in the background so it never adds latency to the bar. Best-effort.
#
# Per render this used to cost awk + mkdir + shasum + awk + cat (~35 ms). Now:
# integer math for the tokens, `[ -d ]` before mkdir, sha1 in bash, `$(<file)`
# for cat (each only while that tool exists, so a missing one still fails the
# old way), and the model report below reuses this sha1 — both key on
# $STACKBOARD_RUN_ID whenever that report runs.

# dec6 STR: dec6_v = STR × 10^6 when STR is a plain decimal (≤6 integer and ≤6
# fraction digits); fails for anything else, which then keeps its awk/bc call.
dec6() {
  case "$1" in ''|*[!0123456789.]*|.*|*.|*.*.*) return 1 ;; esac
  dec6_i="${1%%.*}"
  dec6_f="${1#"$dec6_i"}"
  dec6_f="${dec6_f#.}"
  [ ${#dec6_i} -le 6 ] && [ ${#dec6_f} -le 6 ] || return 1
  dec6_f="${dec6_f}000000"
  dec6_v=$((10#$dec6_i * 1000000 + 10#${dec6_f:0:6}))
}
# sha1 STR: sha1_hex = SHA-1 of STR's bytes, in bash arithmetic (3.2-safe).
# ponytail: hand-rolled on purpose — macOS's shasum is a perl script, ~17 ms a
# render (more than everything else here bar jq); this is ~4 ms for a run id.
# Each 64-byte block costs ~3 ms more, so long keys still go to shasum.
sha1() {
  local lc=${LC_ALL+x}$LC_ALL s=$1 n i=0 j k o t x a b c d e f M h0 h1 h2 h3 h4
  local -a m w
  LC_ALL=C # bytes, not characters
  n=${#s}
  while ((i < n)); do
    printf -v x '%d' "'${s:i:1}"
    m[i++]=$((x & 255))
  done
  case "$lc" in x*) LC_ALL=${lc#x} ;; *) unset LC_ALL ;; esac
  m[i++]=128
  while (((i + 8) % 64)); do m[i++]=0; done
  for ((k = 56; k >= 0; k -= 8)); do m[i++]=$(((n * 8 >> k) & 255)); done
  ((h0 = 0x67452301, h1 = 0xEFCDAB89, h2 = 0x98BADCFE, h3 = 0x10325476, h4 = 0xC3D2E1F0, M = 0xFFFFFFFF))
  for ((o = 0; o < i; o += 64)); do
    for ((t = 0; t < 16; t++)); do
      ((j = o + t * 4, w[t] = m[j] << 24 | m[j + 1] << 16 | m[j + 2] << 8 | m[j + 3]))
    done
    for ((t = 16; t < 80; t++)); do
      ((x = w[t - 3] ^ w[t - 8] ^ w[t - 14] ^ w[t - 16], w[t] = (x << 1 | x >> 31) & M))
    done
    ((a = h0, b = h1, c = h2, d = h3, e = h4))
    for ((t = 0; t < 80; t++)); do
      if ((t < 20)); then ((f = (b & c) | (~b & d & M), k = 0x5A827999))
      elif ((t < 40)); then ((f = b ^ c ^ d, k = 0x6ED9EBA1))
      elif ((t < 60)); then ((f = (b & c) | (b & d) | (c & d), k = 0x8F1BBCDC))
      else ((f = b ^ c ^ d, k = 0xCA62C1D6))
      fi
      ((x = ((a << 5 | a >> 27) + f + e + k + w[t]) & M, e = d, d = c, c = (b << 30 | b >> 2) & M, b = a, a = x))
    done
    ((h0 = (h0 + a) & M, h1 = (h1 + b) & M, h2 = (h2 + c) & M, h3 = (h3 + d) & M, h4 = (h4 + e) & M))
  done
  printf -v sha1_hex '%08x%08x%08x%08x%08x' $h0 $h1 $h2 $h3 $h4
}
# sha_key STR: key = the state file's name, sha1 of STR (cksum without shasum).
sha_key() {
  if have shasum && have awk && [ ${#1} -le 100 ]; then
    sha1 "$1"
    key="$sha1_hex"
  elif have awk; then
    key=$(printf '%s' "$1" | (shasum 2>/dev/null || cksum))
    key="${key%% *}"
  else
    key=$(printf '%s' "$1" | (shasum 2>/dev/null || cksum) | awk '{print $1}')
  fi
}
# read_state FILE: state = its contents, as `$(cat FILE 2>/dev/null)` reads them.
read_state() {
  if have cat; then
    { state=$(<"$1"); } 2>/dev/null
  else
    state=$(cat "$1" 2>/dev/null)
  fi
}

ctx_key=""
# Not agy's: its used_percentage does not drop on a compaction — `stackboard hook agy` reports the
# context from its transcript instead.
if [ "$is_agy" != "true" ] && [ -n "$used" ] && [ -n "$window" ] && [ -n "$HOOK_BASE_URL" ]; then
  field cwd
  ctx_cwd="$cwd"
  if [ -n "$ctx_cwd" ]; then
    # used% × window / 100, half-up, as awk's "%d" of (x + 0.5). Integers are
    # exact here: with ≤6 decimals the true value is either a .5 tie or ≥1e-8
    # away from one, and below 1e7 tokens awk's doubles err by far less. A real
    # tie is where awk's own double rounding decides, so that one goes to awk.
    ctx_tokens=""
    if have awk && dec6 "$used"; then
      case "$window" in
        ''|*[!0123456789]*) ;;
        *)
          if [ ${#window} -le 10 ] && { [ $((10#$window)) -eq 0 ] || [ "$dec6_v" -lt $((1000000000000000 / 10#$window)) ]; }; then
            ctx_n=$((dec6_v * 10#$window))
            ctx_r=$((ctx_n % 100000000))
            if [ "$ctx_r" -ne 50000000 ]; then
              ctx_tokens=$((ctx_n / 100000000))
              [ "$ctx_r" -gt 50000000 ] && ctx_tokens=$((ctx_tokens + 1))
            fi
          fi
          ;;
      esac
    fi
    [ -z "$ctx_tokens" ] && ctx_tokens=$(awk -v u="$used" -v w="$window" 'BEGIN { printf "%d", (u * w / 100) + 0.5 }' 2>/dev/null)
    ctx_bucket=$((ctx_tokens / 1000))
    state_dir="${TMPDIR:-/tmp}/stackboard-ctx"
    [ -d "$state_dir" ] || mkdir -p "$state_dir" 2>/dev/null
    sha_key "${STACKBOARD_RUN_ID:-$ctx_cwd}"
    ctx_key="$key"
    ctx_state="$state_dir/$ctx_key"
    read_state "$ctx_state"
    if [ "$state" != "$ctx_bucket" ]; then
      printf '%s' "$ctx_bucket" > "$ctx_state" 2>/dev/null
      ctx_payload=$(jq -cn --arg c "$ctx_cwd" --argjson t "$ctx_tokens" '{cwd:$c, tokens:$t}' 2>/dev/null)
      [ -n "$ctx_payload" ] && curl -sS -X POST -H 'content-type: application/json' \
        -d "$ctx_payload" --max-time 1 "$HOOK_BASE_URL/api/runs/context?run=$STACKBOARD_RUN_ID" >/dev/null 2>&1 &
    fi
  fi
fi

# Report a model change (native /model picker) to StackBoard so a fresh session
# can adopt it as its launcher and Stop-and-Switch onto it. Debounced on the
# model string per run (state file) so we fire once per change, in the
# background so it never adds latency. Best-effort; the server no-ops unless the
# session is fresh and the model maps to a different launcher.
if [ -n "$model_id$model_display" ] && [ -n "$HOOK_BASE_URL" ] && [ -n "$STACKBOARD_RUN_ID" ]; then
  field cwd
  mdl_cwd="$cwd"
  mdl_id="$model_id"
  mdl_name="$model_display"
  mdl_sig="$mdl_id|$mdl_name"
  state_dir="${TMPDIR:-/tmp}/stackboard-model"
  [ -d "$state_dir" ] || mkdir -p "$state_dir" 2>/dev/null
  # Same input as ctx_key's (RUN_ID is set here), so the same hash — unless a
  # tool is missing, where the old second pipeline's stderr is the behaviour.
  if [ -n "$ctx_key" ] && have shasum && have awk; then
    mdl_key="$ctx_key"
  else
    sha_key "$STACKBOARD_RUN_ID"
    mdl_key="$key"
  fi
  mdl_state="$state_dir/$mdl_key"
  read_state "$mdl_state"
  if [ "$state" != "$mdl_sig" ]; then
    printf '%s' "$mdl_sig" > "$mdl_state" 2>/dev/null
    mdl_payload=$(jq -cn --arg c "$mdl_cwd" --arg i "$mdl_id" --arg n "$mdl_name" \
      '{cwd:$c, modelId:$i, modelName:$n}' 2>/dev/null)
    [ -n "$mdl_payload" ] && curl -sS -X POST -H 'content-type: application/json' \
      -d "$mdl_payload" --max-time 1 "$HOOK_BASE_URL/api/runs/model?run=$STACKBOARD_RUN_ID" >/dev/null 2>&1 &
  fi
fi

# Format the context window as a short token count (1M / 200K / 50K).
fmt_tokens() {
  n="$1"
  [ -z "$n" ] && { printf ''; return; }
  if [ "$n" -ge 1000000 ] 2>/dev/null; then
    printf '%dM' $((n / 1000000))
  elif [ "$n" -ge 1000 ] 2>/dev/null; then
    printf '%dK' $((n / 1000))
  else
    printf '%d' "$n"
  fi
}
window_str=$(fmt_tokens "$window")

# Current dir + added dirs for line 2
field current_dir
field added_dirs

# Username. Prefer $USER — task PTYs are spawned by the detached PTY daemon,
# outside the login session's directory-service context, where `whoami`'s
# getpwuid() lookup fails and falls back to the raw UID (e.g. "502"). The login
# shell still exports USER, so it resolves the name; whoami is the fallback.
username="${USER:-$(whoami)}"

# ANSI helpers
RESET='\033[0m'
CYAN='\033[96m'          # bright cyan  — model name
DIM_ITALIC='\033[2;3m'   # dim + italic — effort
MAGENTA='\033[95m'       # bright magenta — perm (normal)
RED='\033[91m'           # bright red — bypassPermissions
DIM_GRAY='\033[2;37m'    # dim gray — separators, empty bar
BRIGHT_BLUE='\033[94m'   # bright blue — cwd path
DIM_BLUE='\033[2;34m'    # dimmer blue — leading ~
GREEN='\033[92m'         # bright green — username
YELLOW='\033[93m'        # bright yellow — (unused, kept for reference)

prefix="${GREEN}${username}${RESET}"

# Model + effort + window (e.g. "Opus 4.7@high@1M")
model_extras=""
[ -n "$effort" ] && model_extras="${model_extras}${DIM_ITALIC}@${effort}${RESET}"
[ -n "$window_str" ] && model_extras="${model_extras}${DIM_ITALIC}@${window_str}${RESET}"
model_str="${CYAN}${model}${RESET}${model_extras}"

# Launcher name (set by StackBoard's PTY spawn) — leads line 1.
launcher_str=""
if [ -n "$STACKBOARD_LAUNCHER_NAME" ]; then
  launcher_str="${DIM_ITALIC}${STACKBOARD_LAUNCHER_NAME}${RESET}"
fi

# Visible width of line 1's fixed part ("launcher | model@effort@window"),
# used to size the context bar so the whole line fits in `cols`. Every piece
# here is ASCII, so byte length (${#var}) equals column width.
line1_base_len=${#model}
[ -n "$line_indent" ] && line1_base_len=$((line1_base_len + ${#line_indent}))
[ -n "$STACKBOARD_LAUNCHER_NAME" ] && line1_base_len=$((line1_base_len + ${#STACKBOARD_LAUNCHER_NAME} + 3))
[ -n "$effort" ] && line1_base_len=$((line1_base_len + ${#effort} + 1))
[ -n "$window_str" ] && line1_base_len=$((line1_base_len + ${#window_str} + 1))
# "[T] " — this session exports traces: STACKBOARD_TRACING rides in the same
# --settings env as the OTLP config (Claude Code hides OTEL_* from statuslines).
[ -n "$STACKBOARD_TRACING" ] && line1_base_len=$((line1_base_len + 4))
# "[R] " — Remote Control: StackBoard passed --remote-control and the session is
# on a claude.ai login. An API key / gateway / Bedrock / Vertex session ignores
# the flag, so it draws no tag.
remote_control=""
[ -n "$STACKBOARD_REMOTE_CONTROL" ] &&
  [ -z "$ANTHROPIC_API_KEY$ANTHROPIC_AUTH_TOKEN$CLAUDE_CODE_USE_BEDROCK$CLAUDE_CODE_USE_VERTEX$CLAUDE_CODE_USE_FOUNDRY" ] &&
  remote_control=1
[ -n "$remote_control" ] && line1_base_len=$((line1_base_len + 4))

# Permission indicator — its own line, with double-chevron prefix.
if [ "$perm" = "bypassPermissions" ]; then
  perm_str="${RED}▶▶ bypass permissions on${RESET}"
elif [ -n "$perm" ]; then
  perm_str="${MAGENTA}▶▶ ${perm}${RESET}"
else
  perm_str=""
fi

# Context bar: up to 20 chars, color by usage level. The percentage is always
# shown; the bar shrinks (and disappears) when the line gets too narrow. The
# chrome reserves "<bar><sp>NN%" = bar_max + 1 + ${#pct} cols on the line, plus
# the leading " | " separator already counted via line1_base_len.
if [ -n "$used" ]; then
  printf -v pct "%.0f" "$used"
  # Reserve cols for " | " separator (3) + space before pct (1) + pct digits + "%" (1).
  bar_max=$((cols - line1_base_len - 5 - ${#pct}))
  # Cap aggressively: at most 15% of total terminal width, never above 20 chars.
  pct_cap=$((cols * 15 / 100))
  [ "$bar_max" -gt "$pct_cap" ] && bar_max="$pct_cap"
  [ "$bar_max" -gt 20 ] && bar_max=20

  # The three bc calls (~5 ms each) become integer math on used × 10^6 when
  # `used` is a plain decimal (dec6) and bc is there to have answered.
  used_int=""
  have bc && dec6 "$used" && used_int="$dec6_v"
  if [ -n "$used_int" ]; then
    if [ "$used_int" -ge 90000000 ]; then
      BAR_COLOR='\033[91m'
    elif [ "$used_int" -ge 70000000 ]; then
      BAR_COLOR='\033[93m'
    else
      BAR_COLOR='\033[92m'
    fi
  elif [ "$(echo "$used >= 90" | bc -l 2>/dev/null)" = "1" ]; then
    BAR_COLOR='\033[91m'
  elif [ "$(echo "$used >= 70" | bc -l 2>/dev/null)" = "1" ]; then
    BAR_COLOR='\033[93m'
  else
    BAR_COLOR='\033[92m'
  fi

  if [ "$bar_max" -ge 2 ]; then
    # printf "%.0f" of bc's exact quotient: round half to EVEN. The quotient has
    # ≤8 decimals, so it is either an exact tie or ≥1e-8 from one — far past a
    # double's error at these sizes — but printf reads it through strtold, which
    # honours a comma-decimal locale, so only a C/en locale takes the shortcut.
    case "${LC_ALL:-${LC_NUMERIC:-$LANG}}" in
      ''|C|POSIX|C.*|en_*) ;;
      *) used_int="" ;;
    esac
    if [ -n "$used_int" ]; then
      fill_n=$((used_int * bar_max))
      filled=$((fill_n / 100000000))
      fill_r=$((fill_n % 100000000))
      if [ "$fill_r" -gt 50000000 ] || { [ "$fill_r" -eq 50000000 ] && [ $((filled % 2)) -eq 1 ]; }; then
        filled=$((filled + 1))
      fi
    else
      filled=$(printf "%.0f" "$(echo "$used * $bar_max / 100" | bc -l 2>/dev/null || echo 0)")
    fi
    [ "$filled" -gt "$bar_max" ] 2>/dev/null && filled=$bar_max
    [ "$filled" -lt 0 ] 2>/dev/null && filled=0

    filled_bar=""
    empty_bar=""
    i=0
    while [ "$i" -lt "$filled" ]; do
      filled_bar="${filled_bar}█"
      i=$((i + 1))
    done
    while [ "$i" -lt "$bar_max" ]; do
      empty_bar="${empty_bar}░"
      i=$((i + 1))
    done

    ctx_str="${BAR_COLOR}${filled_bar}${RESET}${DIM_GRAY}${empty_bar}${RESET} ${BAR_COLOR}${pct}%${RESET}"
  elif [ $((cols - line1_base_len - 3 - ${#pct} - 1)) -ge 0 ]; then
    # Bar dropped; the percentage alone still fits after the " | " separator.
    ctx_str="${BAR_COLOR}${pct}%${RESET}"
  else
    # Not even room for the percentage — drop the context section entirely.
    ctx_str=""
  fi
else
  ctx_str=""
fi

SEP="${DIM_GRAY} | ${RESET}"

# Line 1: launcher | model (effort) (window) | bar pct
line1=""
[ -n "$STACKBOARD_TRACING" ] && line1="${GREEN}[T]${RESET} "
[ -n "$remote_control" ] && line1="${line1}${BRIGHT_BLUE}[R]${RESET} "
[ -n "$launcher_str" ] && line1="${line1}${launcher_str}${SEP}"
line1="${line1}${model_str}"
[ -n "$ctx_str" ] && line1="${line1}${SEP}${ctx_str}"

# Assemble line 2: all working dirs, tilde-collapsed, space-separated
# Sets $tc. It was always called as $(tilde_collapse …); printf -v skips that
# fork, and differs from it only in what %b makes of a backslash (a NUL, a \c
# cut, a trailing newline) — so a path holding one keeps the subshell.
tilde_collapse() {
  tc_tail="${1#$HOME}"
  if [ "$tc_tail" != "$1" ]; then
    tc_raw="${DIM_BLUE}~${RESET}${BRIGHT_BLUE}${tc_tail}${RESET}"
  else
    tc_raw="${BRIGHT_BLUE}${1}${RESET}"
  fi
  case "$1" in
    *\\*) tc=$(printf '%b' "$tc_raw") ;;
    *) printf -v tc '%b' "$tc_raw" ;;
  esac
}

# Collect every working dir into one newline-separated list so we can detect
# a shared parent and collapse siblings to `~/parent/{leafA|leafB}`.
paths=""
[ -n "$current_dir" ] && paths="$current_dir"
for d in $added_dirs; do
  [ -z "$d" ] && continue
  if [ -z "$paths" ]; then
    paths="$d"
  else
    paths="$paths
$d"
  fi
done
# Non-empty lines, as `grep -c '.'` counts them — without the grep.
if have grep; then
  path_count=0
  rest="$paths$nl"
  while [ -n "$rest" ]; do
    [ -n "${rest%%"$nl"*}" ] && path_count=$((path_count + 1))
    rest="${rest#*"$nl"}"
  done
else
  path_count=$(printf '%s\n' "$paths" | grep -c '.')
fi

line2=""
if [ "$path_count" -le 1 ]; then
  [ -n "$paths" ] && tilde_collapse "$paths" && line2="$tc"
else
  # Trim the first path one component at a time until every entry sits under it.
  if have head; then
    common="${paths%%"$nl"*}"
  else
    common=$(printf '%s\n' "$paths" | head -1)
  fi
  while [ -n "$common" ] && [ "$common" != "/" ]; do
    ok=1
    while IFS= read -r p; do
      [ -z "$p" ] && continue
      case "$p" in
        "$common"/*) ;;
        *) ok=0; break ;;
      esac
    done <<EOF
$paths
EOF
    [ "$ok" = "1" ] && break
    common="${common%/*}"
  done

  if [ -n "$common" ] && [ "$common" != "/" ]; then
    leaves_colored=""
    while IFS= read -r p; do
      [ -z "$p" ] && continue
      leaf="${p#$common/}"
      if [ -z "$leaves_colored" ]; then
        leaves_colored="${BRIGHT_BLUE}${leaf}${RESET}"
      else
        leaves_colored="${leaves_colored}${DIM_GRAY}|${RESET}${BRIGHT_BLUE}${leaf}${RESET}"
      fi
    done <<EOF
$paths
EOF
    tilde_collapse "$common"
    line2="${tc}${DIM_GRAY}/{${RESET}${leaves_colored}${DIM_GRAY}}${RESET}"
  else
    while IFS= read -r p; do
      [ -z "$p" ] && continue
      if [ -z "$line2" ]; then
        tilde_collapse "$p"
        line2="$tc"
      else
        tilde_collapse "$p"
        line2="${line2}${DIM_GRAY}  ${RESET}${tc}"
      fi
    done <<EOF
$paths
EOF
  fi
fi

# Line 2: username@cwd
if [ -n "$line2" ]; then
  line2="${prefix}${DIM_GRAY}@${RESET}${line2}"
else
  line2="${prefix}"
fi

if [ -n "$line_indent" ]; then
  line1="${line_indent}${line1}"
  line2="${line_indent}${line2}"
  [ -n "$perm_str" ] && perm_str="${line_indent}${perm_str}"
fi

# Line 3: permission indicator (only when set)
out="${line1}
${line2}"
[ -n "$perm_str" ] && out="${out}
${perm_str}"

# Hard-clip every line to the terminal width so nothing spills past the
# session's terminal box. Claude doesn't reliably truncate multi-line custom
# statuslines, so a long path / model name / context bar would otherwise
# overflow on a narrow tile. perl counts visible codepoints (skipping ANSI SGR
# runs) and re-emits a reset after any cut so color can't bleed. Falls back to
# the raw output if perl is unavailable.
if command -v perl >/dev/null 2>&1; then
  printf "%b" "$out" | COLS="$cols" perl -CSDA -0777 -ne '
    my $cols = $ENV{COLS};
    my @lines;
    for my $line (split /\n/, $_, -1) {
      my ($vis, $res, $trunc) = (0, "", 0);
      while ($line =~ /\G(\e\[[0-9;?]*[A-Za-z]|.)/gcs) {
        my $t = $1;
        if ($t =~ /^\e/) { $res .= $t }
        elsif ($vis < $cols) { $res .= $t; $vis++ }
        else { $trunc = 1; last }
      }
      $res .= "\e[0m" if $trunc;
      push @lines, $res;
    }
    print join("\n", @lines);
  '
else
  printf "%b" "$out"
fi
