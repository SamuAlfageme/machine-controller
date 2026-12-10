#!/usr/bin/env bash
# Verify the extraDHCPOptions PoC on a KKP user cluster (checks from STAGING-TEST.md §5).
#
# Usage:
#   hack/poc-verify-extra-dhcp-options.sh -d <machinedeployment> [-n kube-system] [--all-nodes]
#                                         [--test-cleanup] [--test-failure]
#
# Needs: kubectl (KUBECONFIG = the user cluster), openstack CLI authenticated
# against the cluster's OpenStack project (OS_CLOUD or OS_* env), jq.
# Optional: DEBUG_NS (default kube-system) = namespace for the node-debug pods; it
#           must allow privileged pods (Pod Security "privileged"). With
#           CREATE_DEBUG_NS=1 the script creates it with that label if missing.
#           PROM_URL (e.g. http://localhost:9090) to query node_timex_sync_status,
#           PROM_NODE_LABEL (default "node") = the label holding the node name.
#
# Read-only by default. --test-cleanup scales the MD down by one and back up;
# --test-failure creates a temporary MD whose server creation fails, then deletes it.

set -uo pipefail

NS=kube-system
MD=""
ALL_NODES=false
TEST_CLEANUP=false
TEST_FAILURE=false
MARKER="machine-controller managed port, machine-uid="
DEBUG_IMAGE="${DEBUG_IMAGE:-docker.io/library/busybox:1.36}"
DEBUG_NS="${DEBUG_NS:-kube-system}"
WAIT_SECS="${WAIT_SECS:-600}"

while [[ $# -gt 0 ]]; do
  case "$1" in
    -d|--deployment) MD="$2"; shift 2 ;;
    -n|--namespace) NS="$2"; shift 2 ;;
    --all-nodes) ALL_NODES=true; shift ;;
    --test-cleanup) TEST_CLEANUP=true; shift ;;
    --test-failure) TEST_FAILURE=true; shift ;;
    -h|--help) sed -n '2,16p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done
[[ -n "$MD" ]] || { echo "missing -d <machinedeployment>" >&2; exit 2; }
for bin in kubectl openstack jq; do
  command -v "$bin" >/dev/null || { echo "missing dependency: $bin" >&2; exit 2; }
done

PASS=0 FAIL=0 WARN=0
if [[ -t 1 ]]; then G=$'\e[32m' R=$'\e[31m' Y=$'\e[33m' B=$'\e[1m' N=$'\e[0m'; else G='' R='' Y='' B='' N=''; fi
pass() { echo "  ${G}PASS${N} $*"; PASS=$((PASS+1)); }
fail() { echo "  ${R}FAIL${N} $*"; FAIL=$((FAIL+1)); }
warn() { echo "  ${Y}WARN${N} $*"; WARN=$((WARN+1)); }
skip() { echo "  SKIP $*"; }
section() { echo; echo "${B}$*${N}"; }

k() { kubectl -n "$NS" "$@"; }

# ---------------------------------------------------------------- inputs
section "MachineDeployment $NS/$MD"
md_json=$(k get machinedeployment "$MD" -o json) || { echo "cannot read MachineDeployment" >&2; exit 2; }
opts_json=$(jq -c '.spec.template.spec.providerSpec.value.cloudProviderSpec.extraDHCPOptions // []' <<<"$md_json")
if [[ "$opts_json" == "[]" ]]; then
  fail "extraDHCPOptions is not set on the MachineDeployment (dashboard may have dropped it)"
  echo; echo "Nothing else to verify."; exit 1
fi
pass "extraDHCPOptions = $opts_json"

# Machines owned by this MD (via its MachineSets).
machines_of_md() {
  local ms
  ms=$(k get machinesets -o json | jq -r --arg md "$MD" \
    '.items[] | select(any(.metadata.ownerReferences[]?; .kind=="MachineDeployment" and .name==$md)) | .metadata.name')
  k get machines -o json | jq -c --arg ms "$ms" \
    '[.items[] | select(any(.metadata.ownerReferences[]?; .kind=="MachineSet" and (.name as $n | ($ms | split("\n") | index($n)))))]'
}
machines=$(machines_of_md)
count=$(jq length <<<"$machines")
[[ "$count" -gt 0 ]] || { fail "no Machines found for $MD"; exit 1; }
echo "  $count machine(s): $(jq -r '[.[].metadata.name] | join(", ")' <<<"$machines")"

# NTP server IPs, for matching on the node (comma-separated values are split).
mapfile -t opt_values < <(jq -r '.[] | select(.name=="ntp-server" or .name=="ntp_server" or .name=="42") | .value | split(",")[] | gsub("^\\s+|\\s+$";"")' <<<"$opts_json")

# ---------------------------------------------------------------- per machine: OpenStack side
port_for_machine() { # $1 machine name, $2 uid -> port JSON or empty
  local id
  for id in $(openstack port list --name "$1" -f value -c ID 2>/dev/null); do
    local p; p=$(openstack port show "$id" -f json) || continue
    if [[ $(jq -r .description <<<"$p") == "${MARKER}$2" ]]; then echo "$p"; return; fi
  done
}

check_machine_openstack() { # $1 machine JSON
  local name uid server_id port
  name=$(jq -r .metadata.name <<<"$1"); uid=$(jq -r .metadata.uid <<<"$1")
  section "Machine $name (uid $uid)"

  server_id=$(openstack server list --name "^${name}\$" -f value -c ID 2>/dev/null | head -1)
  [[ -n "$server_id" ]] || { fail "no OpenStack server named $name"; return; }

  port=$(port_for_machine "$name" "$uid")
  if [[ -z "$port" ]]; then
    fail "port pre-created: no port named $name with marker '${MARKER}${uid}' (machine may predate the patch)"
    return
  fi
  pass "port pre-created: $(jq -r .id <<<"$port")"

  # extra_dhcp_opts: every configured option present with the same value.
  local missing
  missing=$(jq -c --argjson want "$opts_json" '
      (.extra_dhcp_opts // []) as $have
      | [$want[] | select(. as $w | any($have[]; .opt_name==$w.name and .opt_value==$w.value) | not)]' <<<"$port")
  if [[ "$missing" == "[]" ]]; then
    pass "extra_dhcp_opts on port: $(jq -c '[.extra_dhcp_opts[] | {opt_name,opt_value}]' <<<"$port")"
  else
    fail "extra_dhcp_opts missing on port: $missing (port has $(jq -c '.extra_dhcp_opts' <<<"$port"))"
  fi

  # Attached to the server and active.
  local dev status
  dev=$(jq -r .device_id <<<"$port"); status=$(jq -r .status <<<"$port")
  if [[ "$dev" == "$server_id" && "$status" == "ACTIVE" ]]; then
    pass "port attached: device_id=$server_id, ACTIVE"
  else
    fail "port attached: device_id=$dev (server $server_id), status=$status"
  fi

  # Security groups (or port security deliberately off).
  local psec sgs
  psec=$(jq -r '.port_security_enabled' <<<"$port")
  sgs=$(jq -r '(.security_group_ids // []) | join(",")' <<<"$port")
  if [[ "$psec" == "false" ]]; then
    pass "security groups: port security disabled (disablePortSecurity)"
  elif [[ -n "$sgs" ]]; then
    local names; names=$(for s in ${sgs//,/ }; do openstack security group show "$s" -f value -c name 2>/dev/null; done | paste -sd, -)
    pass "security groups on port: ${names:-$sgs}"
  else
    fail "security groups: port has none, but port security is enabled"
  fi
}

# ---------------------------------------------------------------- per node: guest side
ensure_debug_ns() {
  if ! kubectl get ns "$DEBUG_NS" >/dev/null 2>&1; then
    if [[ "${CREATE_DEBUG_NS:-0}" == "1" ]]; then
      kubectl create ns "$DEBUG_NS" >/dev/null && echo "  created namespace $DEBUG_NS"
    else
      echo "  namespace $DEBUG_NS does not exist (set CREATE_DEBUG_NS=1 to create it)"; return
    fi
  fi
  local level
  level=$(kubectl get ns "$DEBUG_NS" -o jsonpath='{.metadata.labels.pod-security\.kubernetes\.io/enforce}')
  if [[ -n "$level" && "$level" != "privileged" ]]; then
    if [[ "${CREATE_DEBUG_NS:-0}" == "1" ]]; then
      kubectl label ns "$DEBUG_NS" pod-security.kubernetes.io/enforce=privileged --overwrite >/dev/null \
        && echo "  labelled namespace $DEBUG_NS pod-security enforce=privileged (was $level)"
    else
      echo "  note: namespace $DEBUG_NS enforces Pod Security '$level'; node debug pods need 'privileged'"
    fi
  fi
}

run_on_node() { # $1 node, $2 script; prints output, cleans up the debug pod
  local out
  out=$(kubectl debug "node/$1" -n "$DEBUG_NS" -i -q --profile=sysadmin --image="$DEBUG_IMAGE" \
          -- chroot /host /bin/sh -c "$2" 2>&1)
  kubectl -n "$DEBUG_NS" get pods -o name 2>/dev/null | grep "^pod/node-debugger-$1-" \
    | xargs -r kubectl -n "$DEBUG_NS" delete --wait=false >/dev/null 2>&1
  echo "$out"
}

NODE_SCRIPT='
echo "@@lease"
networkctl status --no-pager 2>/dev/null | grep -iE "NTP"
nmcli -f DHCP4 device show 2>/dev/null | grep -iE "ntp"
if command -v chronyc >/dev/null 2>&1; then
  echo "@@client chrony"
  echo "@@conf"
  for f in /etc/chrony.conf /etc/chrony/chrony.conf /etc/chrony/conf.d/*.conf /etc/chrony.d/*.conf; do
    [ -f "$f" ] && grep -HE "^(sourcedir|confdir|pool|server)" "$f"
  done
  echo "@@dhcp"; cat /run/chrony-dhcp/*.sources 2>/dev/null
  echo "@@sources"; chronyc -n sources 2>&1
  echo "@@tracking"; chronyc tracking 2>&1
else
  echo "@@client timesyncd"
  echo "@@sources"; timedatectl timesync-status 2>&1
  echo "@@tracking"; timedatectl show -p NTPSynchronized 2>&1
fi'

section_of() { awk -v s="@@$2" '$0==s{f=1;next} /^@@/{f=0} f' <<<"$1"; }

check_node() { # $1 node name
  local node="$1" out client
  section "Node $node"
  out=$(run_on_node "$node" "$NODE_SCRIPT")
  client=$(grep -m1 '^@@client' <<<"$out" | awk '{print $2}')
  if [[ -z "$client" ]]; then
    fail "could not run checks on node (kubectl debug output: $(head -3 <<<"$out"))"
    grep -q 'violates PodSecurity' <<<"$out" && echo "        hint: DEBUG_NS=$DEBUG_NS rejects privileged pods; use DEBUG_NS=<privileged ns> or CREATE_DEBUG_NS=1 DEBUG_NS=poc-node-debug"
    return
  fi

  local sources tracking
  sources=$(section_of "$out" sources); tracking=$(section_of "$out" tracking)

  if [[ "$client" == "chrony" ]]; then
    local conf; conf=$(section_of "$out" conf)
    if grep -q 'sourcedir /run/chrony-dhcp' <<<"$conf"; then
      pass "chrony config has 'sourcedir /run/chrony-dhcp' ($(grep 'sourcedir /run/chrony-dhcp' <<<"$conf" | cut -d: -f1 | head -1))"
    elif [[ -z "$conf" ]]; then
      warn "no chrony config file found in the usual places"
    else
      fail "chrony config has no 'sourcedir /run/chrony-dhcp' -> DHCP NTP servers are ignored"
      sed 's/^/        /' <<<"$conf"
    fi
  fi

  local v found=true lease
  lease=$(section_of "$out" lease)
  for v in "${opt_values[@]}"; do
    if grep -qF -- "$v" <<<"$lease"; then pass "DHCP lease carries NTP server $v"
    elif [[ -n "$lease" ]]; then fail "DHCP lease has NTP info but not $v: $(tr '\n' ' ' <<<"$lease")"
    else warn "DHCP lease shows no NTP server (networkctl/nmcli) -> option 42 not delivered or not requested"; fi
  done
  for v in "${opt_values[@]}"; do
    if grep -qF -- "$v" <<<"$sources$(section_of "$out" dhcp)"; then
      pass "NTP server $v in use by $client"
    else
      found=false
      warn "NTP server $v not in use by $client"
    fi
  done
  $found || echo "$sources" | sed 's/^/        /'

  if [[ "$client" == "chrony" ]]; then
    if grep -qE 'Leap status *: Normal' <<<"$tracking"; then
      pass "clock synced: $(grep -E 'Reference ID|System time' <<<"$tracking" | tr -s ' ' | paste -sd';' -)"
    else
      fail "clock not synced: $(grep -E 'Leap status' <<<"$tracking" | tr -s ' ')"
    fi
  else
    if grep -q 'NTPSynchronized=yes' <<<"$tracking"; then pass "clock synced (timesyncd)"
    else fail "clock not synced (timesyncd: $tracking)"; fi
  fi

  if [[ -n "${PROM_URL:-}" ]]; then
    local label="${PROM_NODE_LABEL:-node}" val
    val=$(curl -fsSG "$PROM_URL/api/v1/query" --data-urlencode "query=node_timex_sync_status{${label}=\"$node\"}" \
          | jq -r '.data.result[0].value[1] // empty')
    case "$val" in
      1) pass "Prometheus node_timex_sync_status{$label=\"$node\"} = 1" ;;
      "") warn "Prometheus: no node_timex_sync_status series with $label=\"$node\"" ;;
      *) fail "Prometheus node_timex_sync_status = $val" ;;
    esac
  fi
}

# ---------------------------------------------------------------- run per machine/node
ensure_debug_ns
first=true
while read -r m; do
  check_machine_openstack "$m"
  node=$(jq -r '.status.nodeRef.name // empty' <<<"$m")
  if [[ -z "$node" ]]; then warn "machine $(jq -r .metadata.name <<<"$m") has no node yet"; continue; fi
  if $first || $ALL_NODES; then check_node "$node"; first=false; fi
done < <(jq -c '.[]' <<<"$machines")
$ALL_NODES || printf '\n  (node checks ran on the first node only; use --all-nodes for every node)\n'

# ---------------------------------------------------------------- orphans
section "Orphaned managed ports in the project"
all_uids=$(kubectl get machines -A -o json | jq -r '.items[].metadata.uid')
orphans=0
# `port list` has no description column, so inspect candidate ports one by one:
# managed ports are either unattached or owned by Nova (compute:*).
while read -r id; do
  p=$(openstack port show "$id" -f json) || continue
  desc=$(jq -r '.description // ""' <<<"$p")
  [[ "$desc" == "$MARKER"* ]] || continue
  uid="${desc#"$MARKER"}"
  if ! grep -qxF "$uid" <<<"$all_uids"; then
    fail "orphan: port $id ($(jq -r .name <<<"$p")) for machine uid $uid, which no longer exists (device_id='$(jq -r .device_id <<<"$p")')"
    orphans=$((orphans+1))
  fi
done < <(openstack port list --long -f json \
          | jq -r '.[] | select((."Device Owner" // "") == "" or ((."Device Owner" // "") | startswith("compute:"))) | .ID')
[[ "$orphans" -eq 0 ]] && pass "no managed ports without a live Machine"

# ---------------------------------------------------------------- optional: cleanup on scale-down
wait_until() { # $1 description, $2 command; polls until it succeeds or WAIT_SECS
  local start=$SECONDS
  until eval "$2" >/dev/null 2>&1; do
    (( SECONDS - start > WAIT_SECS )) && { echo "  timed out waiting for: $1"; return 1; }
    sleep 10
  done
}

if $TEST_CLEANUP; then
  section "Cleanup on scale-down (--test-cleanup)"
  replicas=$(jq -r .spec.replicas <<<"$md_json")
  if [[ "$replicas" -lt 1 ]]; then skip "MD has 0 replicas"; else
    before=$(machines_of_md | jq -c '[.[] | {name: .metadata.name, uid: .metadata.uid}]')
    k scale machinedeployment "$MD" --replicas=$((replicas-1)) >/dev/null
    echo "  scaled $MD $replicas -> $((replicas-1)); waiting for a machine to go away..."
    wait_until "machine deletion" '[[ $(machines_of_md | jq length) -lt '"$(jq length <<<"$before")"' ]]'
    after=$(machines_of_md | jq -c '[.[].metadata.uid]')
    gone=$(jq -c --argjson after "$after" '[.[] | select(.uid as $u | $after | index($u) | not)][0]' <<<"$before")
    gname=$(jq -r .name <<<"$gone"); guid=$(jq -r .uid <<<"$gone")
    if [[ "$gname" == "null" ]]; then fail "could not tell which machine was removed"; else
      wait_until "server $gname deleted" '[[ -z $(openstack server list --name "^'"$gname"'\$" -f value -c ID) ]]' \
        && pass "server $gname deleted" || fail "server $gname still exists"
      wait_until "port of $gname deleted" '[[ -z $(port_for_machine "'"$gname"'" "'"$guid"'") ]]' \
        && pass "managed port of $gname deleted" || fail "managed port of $gname still exists"
    fi
    k scale machinedeployment "$MD" --replicas="$replicas" >/dev/null
    echo "  scaled $MD back to $replicas"
  fi
fi

# ---------------------------------------------------------------- optional: failure path
if $TEST_FAILURE; then
  section "Failure path (--test-failure)"
  tmp="${MD}-poc-fail-$RANDOM"
  jq --arg n "$tmp" '
      .metadata = {name: $n, namespace: .metadata.namespace}
      | .spec.replicas = 1
      | .spec.selector.matchLabels = {"poc-fail": $n}
      | .spec.template.metadata.labels = {"poc-fail": $n}
      | .spec.template.spec.providerSpec.value.cloudProviderSpec.serverGroup = "00000000-0000-4000-8000-000000000000"
      | del(.status)' <<<"$md_json" | kubectl create -f - >/dev/null \
    || { warn "could not create temporary MD $tmp (rejected at admission, so no port was created)"; tmp=""; }
  if [[ -n "$tmp" ]]; then
    # The bogus server group passes validation, so the port gets created and
    # then Nova rejects the server: this exercises the post-port failure path.
    echo "  created $tmp with a non-existent server group; waiting for its Machine..."
    wait_until "machine for $tmp" "k get machines -l poc-fail=$tmp -o name | grep -q ."
    fm=$(k get machines -l poc-fail="$tmp" -o json | jq -c '.items[0] | {name: .metadata.name, uid: .metadata.uid}')
    fname=$(jq -r .name <<<"$fm"); fuid=$(jq -r .uid <<<"$fm")
    sleep 60  # give the controller a few reconcile attempts
    k delete machinedeployment "$tmp" --wait=false >/dev/null
    wait_until "machine $fname deleted" "! k get machine $fname"
    if [[ -z $(port_for_machine "$fname" "$fuid") ]]; then pass "no managed port left for failed machine $fname"
    else fail "managed port left behind for failed machine $fname"; fi
  fi
fi

# ---------------------------------------------------------------- summary
echo
echo "${B}Summary:${N} ${G}$PASS passed${N}, ${R}$FAIL failed${N}, ${Y}$WARN warnings${N}"
[[ "$FAIL" -eq 0 ]]
