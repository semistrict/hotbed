// A cloud node's first-boot script: what cloud-init runs, as root, on a
// fresh Ubuntu server the provider installed. It sets the server up as the
// fleet's hand-set hosts are (cladefsd with the bucket and master key,
// Firecracker, hotbed's worker), reporting each step to the controller
// (CloudService.ReportCloudBoot) and the error that stops it.
//
// It holds no secret but its join token: the provider's metadata service
// serves it as user data. The cladefs secrets it asks the controller for
// (TakeCloudBootSecrets), which gives them only until the worker joins, and
// it shuts the metadata service off from workspace VMs and from every user
// but root. Every value goes in base64, so none can break out of the
// script's quoting.
//
// With the cluster's cladefs peer credentials (BootstrapSpec.peerMesh), its
// daemon serves and fetches parts of the bucket's objects from the fleet's
// other daemons: the credentials go to /etc/cladefs/peer-tls, cladefs.toml
// gets [peers] at its public address, the guard opens that one port (every
// call on it mutually authenticated by the hosts' CA), and its worker reports
// the address so the controller adds it to every node's peers.

import installMke2fs from "./mke2fs.sh?raw";

const EXT4_TOOLS = "/opt/hotbed/ext4/bin";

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
	cladefsd: BootArtifact;
	firecracker: BootArtifact;
	/** authorized_keys lines that may SSH in as root; empty keeps port 22 shut. */
	sshKeys: string;
	/**
	 * Whether the cluster has cladefs peer credentials, which
	 * TakeCloudBootSecrets then gives (CladefsSecrets.peer_tls): the node
	 * serves peers, those of its peerSite fetching parts from it, and its
	 * first boot fails without them. When false, the node has no `:9185`
	 * listener, and takes and hands over no cells.
	 */
	peerMesh: boolean;
	/** Label of the nodes near this one, its cladefs's peers (e.g. "vultr-cdg"). */
	peerSite?: string;
	/** The kernel to install, 6.9 or newer: it reboots into it if it runs an older one. */
	kernelPackage: string;
	/** Whether the disk the OS is on holds cells, beside the empty disks; false needs an empty one. */
	cellsOnRootDisk: boolean;
	/**
	 * When it shuts itself down for good, whatever runs on it; 0 never. For a
	 * provider that then deletes the server, should the controller not have.
	 */
	powerOffAtMs: number;
}

/** The port a cladefs daemon serves its peers on, as the fleet's hand-set hosts do. */
export const CLADEFS_PEER_PORT = 9185;
/** Every node's cladefs [peers].site: hostunit.CladefsSite, which says why. */
export const CLADEFS_SITE = "hotbed";
/** Where a node keeps the peer credentials ([peers].tls_dir). */
export const CLADEFS_PEER_TLS_DIR = "/etc/cladefs/peer-tls";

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

/** A time as systemd's OnCalendar takes it, to the second. */
function calendarTime(ms: number): string {
	return `${new Date(ms).toISOString().slice(0, 19).replace("T", " ")} UTC`;
}

/**
 * A timer of its own, set before anything that can fail or hang, so that no
 * server outlives its limit for want of a controller that can delete it. By
 * the clock, not from boot: a reboot does not start it over, and one that was
 * down when it was due goes as it comes back (Persistent).
 */
function powerOffTimer(atMs: number): string {
	if (atMs <= 0) return "";
	return `cat > /etc/systemd/system/hotbed-power-off.service <<'EOF'
[Unit]
Description=Shut this cloud node down: it reached its lifetime

[Service]
Type=oneshot
ExecStart=/usr/bin/systemctl poweroff
EOF
cat > /etc/systemd/system/hotbed-power-off.timer <<'EOF'
[Unit]
Description=This cloud node's lifetime

[Timer]
OnCalendar=${calendarTime(atMs)}
AccuracySec=1s
Persistent=true

[Install]
WantedBy=timers.target
EOF
systemctl daemon-reload
systemctl enable --now hotbed-power-off.timer
# A timer first started past its time never fires.
[[ $(date +%s) -lt ${Math.floor(atMs / 1000)} ]] || { systemctl poweroff; exit 1; }
`;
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
${artifactVars("CLADEFSD", s.cladefsd)}
${artifactVars("FIRECRACKER", s.firecracker)}
CMD_USER=${CLOUD_COMMAND_USER}
SSH_KEYS=$(d '${b64(s.sshKeys.trim())}')
PEER_MESH=${s.peerMesh ? 1 : 0}
PEER_SITE=$(d '${b64((s.peerSite ?? "").trim())}')
PEER_PORT=${CLADEFS_PEER_PORT}
PEER_TLS_DIR=${CLADEFS_PEER_TLS_DIR}
STEP=starting

json() { python3 -Ic 'import json, sys; print(json.dumps(sys.argv[1]))' "$1"; }
# call METHOD JSON: one of CloudService's calls, with the join token.
call() {
  curl -fsS -m 30 --retry 5 --retry-all-errors -X POST "$CTRL/hotbed.v1.CloudService/$1" \\
    -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' --data-binary "$2"
}
# report STEP [ERROR [CELL_ROOT PEER_ADDR PEER_SITE]]: tells the controller
# how far it got (and, with CELL_ROOT, the worker's config).
report() {
  call ReportCloudBoot "{\\"hostname\\":$(json "$HOST"),\\"step\\":$(json "$1"),\\"error\\":$(json "\${2:-}"),\\"cellRoot\\":$(json "\${3:-}"),\\"cladefsPeerAddr\\":$(json "\${4:-}"),\\"cladefsPeerSite\\":$(json "\${5:-}")}" >/dev/null
}
step() { STEP=$1; echo "== $(date -Is) $1"; report "$1" || true; }
trap 'rc=$?; report "$STEP" "exit $rc: $(tail -n 12 /var/log/hotbed-bootstrap.log | tr -d "\\r")" || true' ERR

# fetch URL PATH SHA256 DEST: from URL, else from the controller's PATH.
# Each failure returns, so a caller may retry it (set -e does not reach
# into a function called from a condition).
fetch() {
  local tmp
  tmp=$(mktemp "$4.XXXXXX") || return 1
  if [[ -n $1 ]]; then
    curl -fsSL --retry 5 -o "$tmp" "$1" || { rm -f "$tmp"; return 1; }
  else
    curl -fsSL --retry 5 -H "Authorization: Bearer $TOKEN" -o "$tmp" "$CTRL$2" || { rm -f "$tmp"; return 1; }
  fi
  echo "$3  $tmp" | sha256sum -c --quiet - || { rm -f "$tmp"; return 1; }
  chmod 0755 "$tmp" && mv -f "$tmp" "$4"
}

${powerOffTimer(s.powerOffAtMs)}
# A worker joins under its host's name, and EC2 names a server by its address:
# this name, which cloud-init is to leave alone at later boots.
echo 'preserve_hostname: true' > /etc/cloud/cloud.cfg.d/99-hotbed-hostname.cfg
hostnamectl set-hostname "$HOST"
if [[ -n $SSH_KEYS ]]; then
  # First, so a first boot that fails later can be looked at: root by its
  # keys alone, never a password.
  step "opening ssh to its keys"
  install -d -m 0700 /root/.ssh
  printf '%s\\n' "$SSH_KEYS" >> /root/.ssh/authorized_keys
  chmod 0600 /root/.ssh/authorized_keys
  cat > /etc/ssh/sshd_config.d/10-hotbed.conf <<'EOF'
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin prohibit-password
EOF
  systemctl try-reload-or-restart ssh.service
  SSH_RULE="tcp dport 22 accept"
else
  SSH_RULE=""
fi

step "installing packages"
export DEBIAN_FRONTEND=noninteractive
# cloud-init's and unattended-upgrades' apt runs may hold the lock a while.
# The kernel is 6.9+, which provides pidfs for cladefsd's ServeMemory Mappings backend.
apt-get -o DPkg::Lock::Timeout=900 update -qq
apt-get -o DPkg::Lock::Timeout=900 install -y -qq git xfsprogs nftables ca-certificates curl \\
  build-essential pkg-config libarchive-dev uuid-dev libblkid-dev xz-utils e2fsprogs python3 ${s.kernelPackage}

step "guarding the public network"
# Workers listen on nothing: drop what comes in on the public interface but
# replies (and ssh, when it has keys, and the cladefs peer port in the mesh).
# The metadata service, which serves the join token as user data, is for
# root alone: neither a workspace VM (forwarded) nor another user may
# reach it. The VMs' NAT to anywhere else is left alone.
# Vultr's image enables ufw, whose forward policy (DROP) drops every
# workspace VM's traffic; this guard does its job instead.
if command -v ufw >/dev/null; then
  ufw --force disable
  systemctl disable --now ufw.service
fi
PUB=$(ip -o route get 1.1.1.1 | awk '{for (i = 1; i < NF; i++) if ($i == "dev") print $(i + 1)}')
# Peers reach its daemon at its public address; the port accepts only
# callers whose certificate the hosts' CA signed (mutual TLS, cladefsd).
if [[ $PEER_MESH == 1 ]]; then
  PEER_IP=$(ip -o route get 1.1.1.1 | awk '{for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1)}')
  [[ -n $PEER_IP ]] || { echo "no source address on $PUB for the peer port"; false; }
  PEER_ADDR="$PEER_IP:$PEER_PORT"
  PEER_RULE="tcp dport $PEER_PORT accept"
else
  PEER_ADDR=""
  PEER_RULE=""
fi
cat > /etc/nftables-hotbed.conf <<EOF
table inet hotbed_guard {
  chain input {
    type filter hook input priority 0; policy accept;
    iifname "$PUB" ct state established,related accept
    \${SSH_RULE:+iifname "$PUB" $SSH_RULE}
    \${PEER_RULE:+iifname "$PUB" $PEER_RULE}
    iifname "$PUB" drop
  }
  chain forward {
    type filter hook forward priority 0; policy accept;
    ip daddr 169.254.169.254 drop
  }
  chain output {
    type filter hook output priority 0; policy accept;
    ip daddr 169.254.169.254 meta skuid != 0 drop
  }
}
EOF
cat > /etc/systemd/system/hotbed-guard.service <<'EOF'
[Unit]
Description=Guard a hotbed cloud node's network: no inbound connections but ssh and cladefs peers, metadata for root alone
# Early, as nftables.service is: before the network comes up, with none of
# the default dependencies that would order it after units needing the network.
DefaultDependencies=no
Before=network-pre.target shutdown.target
Wants=network-pre.target
Conflicts=shutdown.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f /etc/nftables-hotbed.conf

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --now hotbed-guard.service

step "building and verifying mke2fs tar import"
bash -s -- ${EXT4_TOOLS} <<'HOTBED_EXT4'
${installMke2fs}
HOTBED_EXT4
# A drop-in survives replacement of the base unit by managed host upgrades.
install -d -m 0755 /etc/systemd/system/machined.service.d
cat > /etc/systemd/system/machined.service.d/hotbed-ext4.conf <<'EOF'
[Service]
Environment=PATH=${EXT4_TOOLS}:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
EOF

step "preparing disks"
# Each whole disk with nothing on it (Vultr's mdisk_mode none leaves the
# disks the OS is not on raw) becomes an XFS filesystem of cladefsd's.
roots=(${s.cellsOnRootDisk ? "/var/lib/cladefsd" : ""})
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
[[ \${#roots[@]} -gt 0 ]] || { echo "no empty disk to keep cells on"; false; }
join() { local IFS=:; echo "$*"; }
under() { local out=() r; for r in "\${roots[@]}"; do out+=("$r/$1"); done; join "\${out[@]}"; }

step "creating users"
id cladefsd >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin cladefsd
usermod -aG kvm cladefsd
id "$CMD_USER" >/dev/null 2>&1 || useradd --create-home --shell /bin/bash "$CMD_USER"
# cladefsd owns cells/ and part-cache/ under each [[disks]] root and keeps its
# ephemeral metadata journal at roots[0]/ephemeral.
for r in "\${roots[@]}"; do
  install -d -m 0711 -o cladefsd -g cladefsd "$r"
  for sub in cells cells/hotbed part-cache; do
    install -d -m 0700 -o cladefsd -g cladefsd "$r/$sub"
  done
done
install -d -m 0700 -o cladefsd -g cladefsd "\${roots[0]}/ephemeral"
install -d -m 0755 -o root -g cladefsd /var/lib/machined/images /var/lib/machined/images/hotbed

step "installing machined and firecracker"
fetch "$CLADEFSD_URL" "$CLADEFSD_PATH" "$CLADEFSD_SHA" /usr/local/bin/machined
fetch "$FIRECRACKER_URL" "$FIRECRACKER_PATH" "$FIRECRACKER_SHA" /usr/local/bin/firecracker

step "configuring machined"
install -d -m 0750 -o root -g cladefsd /etc/cladefs
install -m 0600 /dev/null /etc/cladefs/cladefsd.env
install -m 0600 /dev/null /etc/cladefs/master-key
install -m 0640 -o root -g cladefsd /dev/null /etc/cladefs/cladefs.toml
# The secrets go from the controller's answer to their files, never to the log.
# Also emit /etc/cladefs/cladefs.toml with [bucket].url from cladefsd.env,
# every mounted NVMe root as a [[disks]] entry, and [peers] in the peer mesh.
call TakeCloudBootSecrets "{\\"hostname\\":$(json "$HOST")}" | PEER_ADDR=$PEER_ADDR PEER_TLS_DIR=$PEER_TLS_DIR python3 -Ic '
import grp, json, os, pwd, sys
s = json.load(sys.stdin)
env, key = s.get("cladefsdEnv", ""), s.get("masterKey", "")
if not env or not key:
    sys.exit("the controller gave no cladefs secrets")
with open("/etc/cladefs/cladefsd.env", "w") as f:
    f.write(env if env.endswith("\\n") else env + "\\n")
with open("/etc/cladefs/master-key", "w") as f:
    f.write(key)
peer_addr, tls_dir = os.environ["PEER_ADDR"], os.environ["PEER_TLS_DIR"]
if peer_addr:
    tls = s.get("peerTls") or {}
    files = {"ca.crt": tls.get("caCrt", ""), "peer.crt": tls.get("peerCrt", ""), "peer.key": tls.get("peerKey", "")}
    if not all(files.values()):
        sys.exit("the controller gave no cladefs peer credentials")
    uid, gid = pwd.getpwnam("cladefsd").pw_uid, grp.getgrnam("cladefsd").gr_gid
    os.makedirs(tls_dir, mode=0o750, exist_ok=True)
    os.chown(tls_dir, 0, gid)
    os.chmod(tls_dir, 0o750)
    for name, text in files.items():
        # Only the daemon user reads the key; its group reads the certificates.
        owner, mode = (uid, 0o600) if name == "peer.key" else (0, 0o640)
        path = os.path.join(tls_dir, name)
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, mode)
        with os.fdopen(fd, "w") as f:
            f.write(text if text.endswith("\\n") else text + "\\n")
        os.chown(path, owner, gid)
        os.chmod(path, mode)
bucket = ""
for raw in env.splitlines():
    line = raw.strip()
    if not line or line.startswith("#") or line.startswith(";") or "=" not in line:
        continue
    k, v = line.split("=", 1)
    if k.strip() == "CLADEFSD_BUCKET":
        v = v.strip()
        if len(v) >= 2 and v[0] in ("\\x22", "\\x27") and v[-1] == v[0]:
            v = v[1:-1]
        bucket = v
if not bucket:
    sys.exit("the controller cladefsd-env secret named no CLADEFSD_BUCKET")
roots = sys.argv[1:]
eph = roots[0] + "/ephemeral"
lines = [
    "[daemon]",
    "vm_socket = \\"/run/machined/cladefs-vm.sock\\"",
    "drain_secs = 60",
    "",
    "[bucket]",
    f"url = {json.dumps(bucket)}",
    "",
    "[disk]",
    "part_cache = true",
    f"ephemeral_journal = {json.dumps(eph)}",
    "",
]
for i, r in enumerate(roots):
    lines.extend([
        "[[disks]]",
        f"id = \\"disk-{i}\\"",
        f"path = {json.dumps(r)}",
        "",
    ])
lines.extend(["[peers]", "site = \\"${CLADEFS_SITE}\\""])
if peer_addr:
    lines.extend([
        f"address = {json.dumps(peer_addr)}",
        f"tls_dir = {json.dumps(tls_dir)}",
    ])
lines.append("")
lines.extend([
    "[telemetry]",
    "metrics = \\"127.0.0.1:9184\\"",
    "log_format = \\"json\\"",
    "",
])
with open("/etc/cladefs/cladefs.toml", "w") as f:
    f.write("\\n".join(lines))
' "\${roots[@]}"
cat > /usr/local/sbin/hotbed-setup-host <<'EOF'
#!/bin/bash
set -euo pipefail
# Idempotent host setup for cladefsd's TMO+zram memory governor inside machined:
# ensure swap is on zram alone, raise vm.max_map_count, enable MGLRU, and ensure
# at least MemTotal/2 of zram swap is active.
in_host_mnt() {
  if [[ -r /proc/1/ns/mnt ]] && command -v nsenter >/dev/null 2>&1; then
    nsenter --mount=/proc/1/ns/mnt -- "$@"
  else
    "$@"
  fi
}
while read -r dev _; do
  case "$dev" in
    Filename|""|/dev/zram*) ;;
    /zram*)
      in_host_mnt swapoff "/dev$dev" || true
      in_host_mnt swapon -p 100 "/dev$dev" || true
      ;;
    *) in_host_mnt swapoff "$dev" || true ;;
  esac
done < /proc/swaps
if [[ -w /proc/sys/vm/max_map_count ]]; then
  cur_maps=$(cat /proc/sys/vm/max_map_count)
  if [[ -n $cur_maps && $cur_maps -lt 1048576 ]]; then
    echo 1048576 > /proc/sys/vm/max_map_count
  fi
fi
if [[ -w /sys/kernel/mm/lru_gen/enabled ]]; then
  echo y > /sys/kernel/mm/lru_gen/enabled
fi
if [[ -w /sys/kernel/mm/lru_gen/min_ttl_ms ]]; then
  echo 1000 > /sys/kernel/mm/lru_gen/min_ttl_ms
fi
mem_kb=$(awk '/^MemTotal:/ {print $2}' /proc/meminfo)
swap_kb=$(awk '/^SwapTotal:/ {print $2}' /proc/meminfo)
if [[ -n $mem_kb && -n $swap_kb && $((swap_kb * 2)) -lt $mem_kb ]]; then
  modprobe zram
  dev_num=$(cat /sys/class/zram-control/hot_add)
  echo zstd > "/sys/block/zram$dev_num/comp_algorithm" 2>/dev/null || echo lz4 > "/sys/block/zram$dev_num/comp_algorithm"
  echo $((mem_kb * 1024)) > "/sys/block/zram$dev_num/disksize"
  mkswap "/dev/zram$dev_num" >/dev/null
  in_host_mnt swapon -p 100 "/dev/zram$dev_num"
fi
EOF
chmod 0755 /usr/local/sbin/hotbed-setup-host
cat > /etc/systemd/system/cladefs.slice <<'EOF'
[Unit]
Description=cladefs (machined and embedded cladefsd)

[Slice]
CPUWeight=1
IOWeight=1
EOF
cat > /etc/systemd/system/machined.service <<EOF
[Unit]
Description=cladefs microVM and extent daemon (machined)
After=network-online.target local-fs.target
Wants=network-online.target

[Service]
Type=exec
Slice=cladefs.slice
User=root
Group=root
AmbientCapabilities=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE
CapabilityBoundingSet=CAP_CHOWN CAP_FOWNER CAP_KILL CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_NET_ADMIN CAP_NET_RAW CAP_SYS_ADMIN CAP_SETUID CAP_SETGID CAP_MKNOD CAP_SYS_PTRACE
RuntimeDirectory=machined
RuntimeDirectoryMode=0750
EnvironmentFile=/etc/cladefs/cladefsd.env
LoadCredential=master-key:/etc/cladefs/master-key
Environment=CLADEFS_MASTER_KEY_FILE=%d/master-key
ExecStartPre=+/usr/local/sbin/hotbed-setup-host
ExecStartPre=-/bin/rm -f /run/machined/machined.sock
ExecStart=/usr/local/bin/machined --socket /run/machined/machined.sock --images /var/lib/machined/images --state /run/machined/state --helper /usr/local/bin/firecracker --cladefs-config /etc/cladefs/cladefs.toml --cgroup-base /sys/fs/cgroup/machined-vms
OOMScoreAdjust=600
IOSchedulingClass=best-effort
IOSchedulingPriority=7
LimitNOFILE=1048576
KillSignal=SIGTERM
TimeoutStopSec=90
Restart=always
RestartSec=2
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=\${roots[*]} /run/machined /var/lib/machined/images /sys/fs/cgroup
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=no
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6 AF_NETLINK AF_PACKET
RestrictRealtime=yes
LockPersonality=yes

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload

step "installing hotbed"
# The controller hands out only the build it runs, which may have moved on
# since this server was ordered: ask it which now, and again if it moves
# before the download ends.
for try in 1 2 3; do
  mapfile -t build < <(curl -fsS -m 30 --retry 5 --retry-all-errors -X POST "$CTRL/hotbed.v1.ClusterService/GetBuild" \\
    -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' --data-binary '{"os":"linux","arch":"amd64"}' |
    python3 -Ic 'import json, sys; b = json.load(sys.stdin); print(b.get("downloadUrl", "")); print(b["path"]); print(b["sha256"])')
  [[ \${#build[@]} -eq 3 ]] && fetch "\${build[0]}" "\${build[1]}" "\${build[2]}" /usr/local/bin/hotbed && break
  echo "the controller's build moved, or its download failed; asking again"
  [[ $try -lt 3 ]] || false
done

step "joining"
# The controller sets this node's VM config to these cells before the worker
# first asks for it: this report has to land.
STEP="sending its VM config"
report "configuring the worker" "" "$(under cells/hotbed)" "$PEER_ADDR" "$PEER_SITE"
STEP=joining
# Its state under /var/lib, as the fleet's hosts keep it: Firecracker runs as
# cladefsd and opens its VMs' files there, which root's home (0700) would
# shut it out of.
HOTBED_TOKEN=$TOKEN /usr/local/bin/hotbed worker init "$CTRL" --dir /var/lib/hotbed --user "$CMD_USER" --no-start
install -d -m 0755 /etc/systemd/system/hotbed-worker.service.d
cat > /etc/systemd/system/hotbed-worker.service.d/machined.conf <<'EOF'
[Unit]
After=machined.service
Wants=machined.service
EOF
systemctl daemon-reload

if dpkg --compare-versions "$(uname -r)" lt 6.9; then
  # Boot into the newly installed HWE kernel (>= 6.9, pidfs) before starting
  # machined and hotbed-worker; both units start automatically once it comes up.
  systemctl enable machined.service hotbed-worker.service
  step "rebooting into HWE kernel"
  systemctl reboot
  exit 0
fi

step "starting machined"
systemctl enable --now machined.service
for _ in $(seq 120); do [[ -S /run/machined/machined.sock ]] && break; sleep 1; done
[[ -S /run/machined/machined.sock ]] || { systemctl status --no-pager machined || true; journalctl -u machined --no-pager -n 30 || true; false; }

step "starting the worker"
/usr/local/bin/hotbed worker start --dir /var/lib/hotbed
step "worker started"
`;
}
