#!/usr/bin/env bash
# Lab-only ephemeral provisioning helper. This is not a production PKI or
# secret manager. It creates one protected generation directory with a token or
# short-lived lab TLS/mTLS credential set and a runnable loopback config.
set -euo pipefail
umask 077

usage() {
  cat <<'EOF'
usage: deploy/provision-lab.sh --output NEW_DIR --profile local_token|tls_token|mtls \
  --desktop ID --port PORT [options]

Options:
  --output NEW_DIR       New absolute path to create (must not exist; parent must exist)
  --profile MODE         local_token, tls_token or mtls
  --desktop ID           Desktop ID granted to generated principals
  --port PORT            Loopback port 1..65535 for the generated config
  --engine-id ID         Engine principal ID (default engine)
  --reader-id ID         Read-only principal ID (default reader)
  --metrics-id ID        Metrics-only principal ID (default metrics)
  --enable-metrics       Enable optional /metrics in the generated config
  --probe-seconds SECS   Periodic idle probe interval in seconds 0..600 (default 15)
  --tls-days DAYS        Lab CA/leaf validity in days 1..30 (default 1)
  --generation LABEL     Non-secret generation label (default gen)
  --owner-uid UID        Required owner UID (default current UID; non-root must match)
  --owner-gid GID        Required owner GID (default current GID; non-root must match)
  -h, --help             Show this help

Raw client tokens are written only to protected files under NEW_DIR/client/;
digests and certificate fingerprints are written to NEW_DIR/runtime/credentials.json.
The CA signing key under NEW_DIR/ca/ and all NEW_DIR/client/ material must not
be mounted into the RBee runtime. No raw token is printed or passed in argv.
EOF
}

die() {
  echo "provision-lab.sh: $*" >&2
  exit 1
}

output_dir=""
profile=""
desktop=""
port=""
engine_id="engine"
reader_id="reader"
metrics_id="metrics"
enable_metrics="false"
probe_seconds="15"
tls_days="1"
generation="gen"
owner_uid="$(id -u)"
owner_gid="$(id -g)"

while [ "$#" -gt 0 ]; do
  case "$1" in
    --output) [ "$#" -ge 2 ] || die "--output requires a value"; output_dir="$2"; shift 2 ;;
    --profile) [ "$#" -ge 2 ] || die "--profile requires a value"; profile="$2"; shift 2 ;;
    --desktop) [ "$#" -ge 2 ] || die "--desktop requires a value"; desktop="$2"; shift 2 ;;
    --port) [ "$#" -ge 2 ] || die "--port requires a value"; port="$2"; shift 2 ;;
    --engine-id) [ "$#" -ge 2 ] || die "--engine-id requires a value"; engine_id="$2"; shift 2 ;;
    --reader-id) [ "$#" -ge 2 ] || die "--reader-id requires a value"; reader_id="$2"; shift 2 ;;
    --metrics-id) [ "$#" -ge 2 ] || die "--metrics-id requires a value"; metrics_id="$2"; shift 2 ;;
    --enable-metrics) enable_metrics="true"; shift ;;
    --probe-seconds) [ "$#" -ge 2 ] || die "--probe-seconds requires a value"; probe_seconds="$2"; shift 2 ;;
    --tls-days) [ "$#" -ge 2 ] || die "--tls-days requires a value"; tls_days="$2"; shift 2 ;;
    --generation) [ "$#" -ge 2 ] || die "--generation requires a value"; generation="$2"; shift 2 ;;
    --owner-uid) [ "$#" -ge 2 ] || die "--owner-uid requires a value"; owner_uid="$2"; shift 2 ;;
    --owner-gid) [ "$#" -ge 2 ] || die "--owner-gid requires a value"; owner_gid="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; die "unknown argument: $1" ;;
  esac
done

[ -n "$output_dir" ] || die "--output is required"
[ -n "$profile" ] || die "--profile is required"
[ -n "$desktop" ] || die "--desktop is required"
[ -n "$port" ] || die "--port is required"

case "$profile" in
  local_token|tls_token|mtls) ;;
  *) die "--profile must be local_token, tls_token or mtls" ;;
esac
case "$port" in
  ''|*[!0-9]*) die "--port must be numeric" ;;
esac
if [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
  die "--port must be 1..65535"
fi
case "$probe_seconds" in
  ''|*[!0-9]*) die "--probe-seconds must be numeric" ;;
esac
if [ "$probe_seconds" -gt 600 ]; then
  die "--probe-seconds must be 0..600"
fi
case "$tls_days" in
  ''|*[!0-9]*) die "--tls-days must be numeric" ;;
esac
if [ "$tls_days" -lt 1 ] || [ "$tls_days" -gt 30 ]; then
  die "--tls-days must be 1..30"
fi

for label in "$desktop" "$engine_id" "$reader_id" "$metrics_id" "$generation"; do
  [[ "$label" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]] || die "identifier contains unsupported characters"
done
if [ "$engine_id" = "$reader_id" ] || [ "$engine_id" = "$metrics_id" ] || [ "$reader_id" = "$metrics_id" ]; then
  die "principal IDs must be distinct"
fi

case "$owner_uid" in ''|*[!0-9]*) die "--owner-uid must be numeric" ;; esac
case "$owner_gid" in ''|*[!0-9]*) die "--owner-gid must be numeric" ;; esac
if [ "$(id -u)" -ne 0 ]; then
  if [ "$owner_uid" -ne "$(id -u)" ] || [ "$owner_gid" -ne "$(id -g)" ]; then
    die "non-root provisioning must use the current UID/GID"
  fi
fi

case "$output_dir" in
  /*) ;;
  *) die "--output must be an absolute path" ;;
esac
[[ "$output_dir" =~ ^[A-Za-z0-9._/-]+$ ]] || die "--output contains unsupported characters"
output_dir="$(realpath -m -- "$output_dir")"
[ "$output_dir" != "/" ] || die "refusing to use / as output"
if [ -e "$output_dir" ] || [ -L "$output_dir" ]; then
  die "output path already exists; stage a new generation directory"
fi
parent_dir="$(dirname "$output_dir")"
if [ ! -d "$parent_dir" ] || [ -L "$parent_dir" ]; then
  die "output parent must be an existing real directory"
fi
[ -w "$parent_dir" ] || die "output parent is not writable"
parent_owner="$(stat -c '%u' -- "$parent_dir")" || die "cannot inspect output parent owner"
if [ "$parent_owner" != "$(id -u)" ] && [ "$parent_owner" != "$owner_uid" ]; then
  die "output parent must be owned by the current user or requested owner"
fi
parent_mode="$(stat -c '%a' -- "$parent_dir")" || die "cannot inspect output parent mode"
if [ $(( 8#$parent_mode & 8#022 )) -ne 0 ]; then
  die "output parent must not be group or other writable"
fi

command -v openssl >/dev/null 2>&1 || die "openssl is required"
command -v sha256sum >/dev/null 2>&1 || die "sha256sum is required"

runtime_dir="$output_dir/runtime"
client_dir="$output_dir/client"
ca_dir="$output_dir/ca"

mkdir -m 700 -- "$output_dir"
mkdir -m 700 -- "$runtime_dir"
mkdir -m 700 -- "$client_dir"

gen_token_file() {
  local target="$1"
  openssl rand -hex 32 | tr -d '\n' > "$target"
  chmod 400 -- "$target"
}

token_hash_file() {
  sha256sum "$1" | awk '{print $1}'
}

ca_key=""
ca_cert=""
if [ "$profile" != "local_token" ]; then
  mkdir -m 700 -- "$ca_dir"
  ca_key="$ca_dir/ca.key"
  ca_cert="$ca_dir/ca.crt"
  (
    umask 077
    openssl req -x509 -newkey rsa:2048 -nodes -sha256 -days "$tls_days" \
      -keyout "$ca_key" -out "$ca_cert" \
      -subj "/CN=RBee Lab CA ${generation}" \
      -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
      -addext "keyUsage=critical,keyCertSign,cRLSign" >/dev/null 2>&1
  )
  chmod 400 -- "$ca_key" "$ca_cert"
fi

make_leaf() {
  local key_path="$1"
  local cert_path="$2"
  local common_name="$3"
  local eku="$4"
  local san="$5"
  local work_dir work_ext work_csr
  work_dir="$(mktemp -d "$output_dir/.work.XXXXXX")"
  chmod 700 -- "$work_dir"
  work_ext="$work_dir/ext.cnf"
  work_csr="$work_dir/request.csr"
  {
    echo "basicConstraints=critical,CA:FALSE"
    echo "keyUsage=critical,digitalSignature,keyEncipherment"
    echo "extendedKeyUsage=$eku"
    if [ -n "$san" ]; then
      echo "subjectAltName=$san"
    fi
  } > "$work_ext"
  chmod 600 -- "$work_ext"
  (
    umask 077
    openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$key_path" >/dev/null 2>&1
    openssl req -new -key "$key_path" -out "$work_csr" -sha256 -subj "/CN=${common_name}" >/dev/null 2>&1
    openssl x509 -req -in "$work_csr" -CA "$ca_cert" -CAkey "$ca_key" -CAcreateserial \
      -out "$cert_path" -days "$tls_days" -sha256 -extfile "$work_ext" >/dev/null 2>&1
  )
  rm -f -- "$work_ext" "$work_csr"
  rmdir -- "$work_dir"
  chmod 400 -- "$key_path" "$cert_path"
}

cert_fingerprint_file() {
  openssl x509 -in "$1" -outform DER 2>/dev/null | sha256sum | awk '{print $1}'
}

engine_hash=""
reader_hash=""
metrics_hash=""
engine_fp=""
reader_fp=""
metrics_fp=""

if [ "$profile" = "local_token" ] || [ "$profile" = "tls_token" ]; then
  gen_token_file "$client_dir/engine.token"
  gen_token_file "$client_dir/reader.token"
  gen_token_file "$client_dir/metrics.token"
  engine_hash="$(token_hash_file "$client_dir/engine.token")"
  reader_hash="$(token_hash_file "$client_dir/reader.token")"
  metrics_hash="$(token_hash_file "$client_dir/metrics.token")"
fi
if [ "$profile" = "tls_token" ]; then
  make_leaf "$runtime_dir/server.key" "$runtime_dir/server.crt" "RBee Lab Server ${generation}" "serverAuth" "IP:127.0.0.1,DNS:localhost"
  cp -- "$ca_cert" "$client_dir/ca.crt"
  chmod 400 -- "$client_dir/ca.crt"
fi
if [ "$profile" = "mtls" ]; then
  make_leaf "$runtime_dir/server.key" "$runtime_dir/server.crt" "RBee Lab Server ${generation}" "serverAuth" "IP:127.0.0.1,DNS:localhost"
  cp -- "$ca_cert" "$runtime_dir/ca.crt"
  make_leaf "$client_dir/engine.key" "$client_dir/engine.crt" "RBee Lab Engine ${generation}" "clientAuth" ""
  make_leaf "$client_dir/reader.key" "$client_dir/reader.crt" "RBee Lab Reader ${generation}" "clientAuth" ""
  make_leaf "$client_dir/metrics.key" "$client_dir/metrics.crt" "RBee Lab Metrics ${generation}" "clientAuth" ""
  cp -- "$ca_cert" "$client_dir/ca.crt"
  chmod 400 -- "$client_dir/ca.crt"
  engine_fp="$(cert_fingerprint_file "$client_dir/engine.crt")"
  reader_fp="$(cert_fingerprint_file "$client_dir/reader.crt")"
  metrics_fp="$(cert_fingerprint_file "$client_dir/metrics.crt")"
fi
if [ "$profile" != "local_token" ]; then
  rm -f -- "$ca_dir/ca.srl"
fi

if [ "$profile" = "mtls" ]; then
  cat > "$runtime_dir/credentials.json" <<JSON
{
  "version": 1,
  "certificates": [
    {"id": "$engine_id", "certificate_sha256": "$engine_fp", "desktops": ["$desktop"], "scopes": ["desktop.read", "lease.manage", "input.mouse", "input.keyboard"]},
    {"id": "$reader_id", "certificate_sha256": "$reader_fp", "desktops": ["$desktop"], "scopes": ["desktop.read"]},
    {"id": "$metrics_id", "certificate_sha256": "$metrics_fp", "desktops": ["$desktop"], "scopes": ["metrics.read"]}
  ]
}
JSON
else
  cat > "$runtime_dir/credentials.json" <<JSON
{
  "version": 1,
  "principals": [
    {"id": "$engine_id", "token_sha256": "$engine_hash", "desktops": ["$desktop"], "scopes": ["desktop.read", "lease.manage", "input.mouse", "input.keyboard"]},
    {"id": "$reader_id", "token_sha256": "$reader_hash", "desktops": ["$desktop"], "scopes": ["desktop.read"]},
    {"id": "$metrics_id", "token_sha256": "$metrics_hash", "desktops": ["$desktop"], "scopes": ["metrics.read"]}
  ]
}
JSON
fi
chmod 400 -- "$runtime_dir/credentials.json"

security_json="\"mode\": \"$profile\", \"credentials_file\": \"$runtime_dir/credentials.json\""
if [ "$profile" = "tls_token" ]; then
  security_json="\"mode\": \"$profile\", \"cert_file\": \"$runtime_dir/server.crt\", \"key_file\": \"$runtime_dir/server.key\", \"credentials_file\": \"$runtime_dir/credentials.json\""
elif [ "$profile" = "mtls" ]; then
  security_json="\"mode\": \"$profile\", \"cert_file\": \"$runtime_dir/server.crt\", \"key_file\": \"$runtime_dir/server.key\", \"ca_file\": \"$runtime_dir/ca.crt\", \"credentials_file\": \"$runtime_dir/credentials.json\""
fi
cat > "$runtime_dir/config.json" <<JSON
{
  "server": {
    "host": "127.0.0.1",
    "port": $port,
    "allow_remote": false
  },
  "security": {$security_json},
  "desktop": {
    "id": "$desktop",
    "probe_interval": "${probe_seconds}s"
  },
  "api": {
    "enable_v1": false
  },
  "observability": {
    "enable_metrics": $enable_metrics
  }
}
JSON
chmod 400 -- "$runtime_dir/config.json"

cat > "$output_dir/metadata.json" <<JSON
{
  "schema_version": 1,
  "profile": "$profile",
  "desktop": "$desktop",
  "port": $port,
  "generation": "$generation",
  "engine_id": "$engine_id",
  "reader_id": "$reader_id",
  "metrics_id": "$metrics_id",
  "enable_metrics": $enable_metrics,
  "probe_seconds": $probe_seconds,
  "tls_validity_days": $tls_days,
  "owner_uid": $owner_uid,
  "owner_gid": $owner_gid,
  "runtime_dir": "runtime",
  "client_dir": "client",
  "ca_dir": "$([ "$profile" = "local_token" ] && echo "" || echo "ca")"
}
JSON
chmod 400 -- "$output_dir/metadata.json"

if [ "$(id -u)" -eq 0 ]; then
  chown -R "$owner_uid:$owner_gid" "$output_dir"
fi
find "$output_dir" -type d -exec chmod 700 {} +
find "$output_dir" -type f -exec chmod 400 {} +
if [ -n "$(find "$output_dir" \( ! -uid "$owner_uid" -o ! -gid "$owner_gid" \) -print -quit)" ]; then
  die "provisioned ownership does not match requested UID/GID"
fi

echo "lab_provisioned profile=$profile desktop=$desktop generation=$generation port=$port enable_metrics=$enable_metrics output=$output_dir"
