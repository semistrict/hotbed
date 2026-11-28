// A cloud node's first-boot script: what cloud-init runs, as root, on a
// fresh Ubuntu server the provider installed. It sets the server up as the
// fleet's hand-set hosts are (cladefsd with the bucket and master key,
// Firecracker, hotbed's worker), reporting each step to the controller
// (CloudService.ReportCloudBoot) and the error that stops it.
//
// Every value goes in base64, so no secret or URL can break out of the
// script's quoting.

/** A binary the script downloads: from url, or from the controller's path with the join token. */
export interface BootArtifact {
	url: string;
	path: string;
	sha256: string;
}

export interface BootstrapSpec {
	/** The controller's origin, such as https://hotbed.example.com. */
	controller: string;
	/** The join token (hbj_...) it joins with and reports with. */
	joinToken: string;
	hostname: string;
	hotbed: BootArtifact;
	cladefsd: BootArtifact;
	firecracker: BootArtifact;
	/** cladefsd's environment file: CLADEFSD_BUCKET, CLADEFSD_TOKEN, AWS_*. */
	cladefsdEnv: string;
	masterKey: string;
}

/** The unprivileged user its commands run as. */
export const CLOUD_COMMAND_USER = "hotbed";

function b64(s: string): string {
	const bytes = new TextEncoder().encode(s);
	let bin = "";
	for (const b of bytes) bin += String.fromCharCode(b);
	return btoa(bin);
}

function artifactVars(name: string, a: BootArtifact): string {
	return [
		`${name}_URL=$(d '${b64(a.url)}')`,
		`${name}_PATH=$(d '${b64(a.path)}')`,
		`${name}_SHA=$(d '${b64(a.sha256)}')`,
	].join("\n");
}

export function renderBootstrap(s: BootstrapSpec): string {
	return `#!/bin/bash
# hotbed cloud node first boot (cf-controller/src/cloud/bootstrap.ts). Its log
# is /var/log/hotbed-bootstrap.log.
set -Eeuo pipefail
exec >>/var/log/hotbed-bootstrap.log 2>&1
umask 022
d() { printf %s "$1" | base64 -d; }
CTRL=$(d '${b64(s.controller)}')
TOKEN=$(d '${b64(s.joinToken)}')
HOST=$(d '${b64(s.hostname)}')
${artifactVars("HOTBED", s.hotbed)}
${artifactVars("CLADEFSD", s.cladefsd)}
${artifactVars("FIRECRACKER", s.firecracker)}
CMD_USER=${CLOUD_COMMAND_USER}
STEP=starting

json() { python3 -Ic 'import json, sys; print(json.dumps(sys.argv[1]))' "$1"; }
# report STEP [ERROR [CELL_ROOT]]: tells the controller how far it got.
report() {
  curl -fsS -m 30 --retry 5 --retry-all-errors -X POST "$CTRL/hotbed.v1.CloudService/ReportCloudBoot" \\
    -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \\
    --data-binary "{\\"hostname\\":$(json "$HOST"),\\"step\\":$(json "$1"),\\"error\\":$(json "\${2:-}"),\\"cellRoot\\":$(json "\${3:-}")}" >/dev/null
}
step() { STEP=$1; echo "== $(date -Is) $1"; report "$1" || true; }
trap 'rc=$?; report "$STEP" "exit $rc: $(tail -n 12 /var/log/hotbed-bootstrap.log | tr -d "\\r")" || true' ERR

# fetch URL PATH SHA256 DEST: from URL, else from the controller's PATH.
fetch() {
  local tmp
  tmp=$(mktemp "$4.XXXXXX")
  if [[ -n $1 ]]; then
    curl -fsSL --retry 5 -o "$tmp" "$1"
  else
    curl -fsSL --retry 5 -H "Authorization: Bearer $TOKEN" -o "$tmp" "$CTRL$2"
  fi
  echo "$3  $tmp" | sha256sum -c --quiet -
  chmod 0755 "$tmp"
  mv -f "$tmp" "$4"
}

step "installing packages"
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq git xfsprogs nftables ca-certificates curl python3

step "guarding the public network"
# Workers listen on nothing: drop what comes in on the public interface but
# replies. Forwarding (the VMs' NAT) is left alone.
PUB=$(ip -o route get 1.1.1.1 | awk '{for (i = 1; i < NF; i++) if ($i == "dev") print $(i + 1)}')
cat > /etc/nftables-hotbed.conf <<EOF
table inet hotbed_guard {
  chain input {
    type filter hook input priority 0; policy accept;
    iifname "$PUB" ct state established,related accept
    iifname "$PUB" drop
  }
}
EOF
cat > /etc/systemd/system/hotbed-guard.service <<'EOF'
[Unit]
Description=Drop inbound connections on the public interface (hotbed cloud node)
Before=network-pre.target
Wants=network-pre.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f /etc/nftables-hotbed.conf

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --now hotbed-guard.service

step "preparing disks"
# Each whole disk with nothing on it (Vultr's mdisk_mode none leaves the
# disks the OS is not on raw) becomes an XFS filesystem of cladefsd's.
roots=(/var/lib/cladefsd)
n=0
for dev in $(lsblk -dnpo NAME,TYPE | awk '$2 == "disk" && $1 !~ /zram|loop/ {print $1}'); do
  [[ $(lsblk -nro NAME "$dev" | wc -l) -eq 1 ]] || continue
  [[ -z $(lsblk -nro MOUNTPOINTS "$dev" | tr -d '[:space:]') ]] || continue
  blkid -p "$dev" >/dev/null 2>&1 && continue
  mnt=/mnt/cladefs$n
  n=$((n + 1))
  mkfs.xfs -f -q "$dev"
  mkdir -p "$mnt"
  echo "UUID=$(blkid -s UUID -o value "$dev") $mnt xfs defaults,noatime,nofail 0 2" >> /etc/fstab
  mount "$mnt"
  roots+=("$mnt/cladefsd")
done
join() { local IFS=:; echo "$*"; }
under() { local out=() r; for r in "\${roots[@]}"; do out+=("$r/$1"); done; join "\${out[@]}"; }

step "creating users"
id cladefsd >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin cladefsd
usermod -aG kvm cladefsd
id "$CMD_USER" >/dev/null 2>&1 || useradd --create-home --shell /bin/bash "$CMD_USER"
for r in "\${roots[@]}"; do
  mkdir -p "$r"
  chown cladefsd:cladefsd "$r"
  chmod 0711 "$r"
done

step "installing cladefsd and firecracker"
fetch "$CLADEFSD_URL" "$CLADEFSD_PATH" "$CLADEFSD_SHA" /usr/local/bin/cladefsd
fetch "$FIRECRACKER_URL" "$FIRECRACKER_PATH" "$FIRECRACKER_SHA" /usr/local/bin/firecracker

step "configuring cladefsd"
install -d -m 0750 -o root -g cladefsd /etc/cladefs
install -m 0600 /dev/null /etc/cladefs/cladefsd.env
d '${b64(s.cladefsdEnv.endsWith("\n") ? s.cladefsdEnv : `${s.cladefsdEnv}\n`)}' > /etc/cladefs/cladefsd.env
install -m 0600 /dev/null /etc/cladefs/master-key
d '${b64(s.masterKey)}' > /etc/cladefs/master-key
cat > /etc/systemd/system/cladefs.slice <<'EOF'
[Unit]
Description=cladefs (cladefsd's memory protection)

[Slice]
MemoryLow=4G
EOF
cat > /etc/systemd/system/cladefsd.service <<EOF
[Unit]
Description=cladefs extent daemon (cladefsd)
After=network-online.target local-fs.target
Wants=network-online.target

[Service]
Type=exec
Slice=cladefs.slice
User=cladefsd
Group=cladefsd
SupplementaryGroups=kvm
AmbientCapabilities=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE
CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE
RuntimeDirectory=cladefsd
RuntimeDirectoryMode=0750
EnvironmentFile=/etc/cladefs/cladefsd.env
LoadCredential=master-key:/etc/cladefs/master-key
Environment=CLADEFS_MASTER_KEY_FILE=%d/master-key
Environment=CLADEFSD_GRPC=/run/cladefsd/control.sock
Environment=CLADEFSD_ROOTS=$(under cells)
Environment=CLADEFSD_PART_CACHE=$(under part-cache)
Environment=CLADEFSD_REPLICAS=$(under replicas)
Environment=CLADEFSD_EPHEMERAL=\${roots[0]}/ephemeral
Environment=CLADEFSD_EPHEMERAL_CELLS=$(under ephemeral-cells)
Environment=CLADEFSD_METRICS=127.0.0.1:9184
Environment=CLADEFS_LOG_FORMAT=json
Environment=CLADEFSD_DRAIN=60
ExecStartPre=+/usr/local/bin/cladefsd --setup-host
ExecStart=/usr/local/bin/cladefsd /run/cladefsd/vm.sock
MemoryLow=4G
OOMScoreAdjust=-900
LimitNOFILE=1048576
KillSignal=SIGTERM
TimeoutStopSec=90
Restart=always
RestartSec=2
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=\${roots[*]} /run/cladefsd /sys/fs/cgroup
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=no
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK
RestrictRealtime=yes
LockPersonality=yes

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload

step "installing hotbed"
fetch "$HOTBED_URL" "$HOTBED_PATH" "$HOTBED_SHA" /usr/local/bin/hotbed

step "joining"
# The controller sets this node's VM config to these cells before the worker
# first asks for it: this report has to land.
STEP="sending its VM config"
report "configuring the worker" "" "$(under cells/hotbed)"
STEP=joining
HOTBED_TOKEN=$TOKEN /usr/local/bin/hotbed worker init "$CTRL" --user "$CMD_USER" --no-start

step "starting cladefsd"
systemctl enable --now cladefsd.service
for _ in $(seq 120); do [[ -S /run/cladefsd/control.sock ]] && break; sleep 1; done
[[ -S /run/cladefsd/control.sock ]] || { systemctl status --no-pager cladefsd || true; journalctl -u cladefsd --no-pager -n 30 || true; false; }

step "starting the worker"
/usr/local/bin/hotbed worker start
step "worker started"
`;
}
