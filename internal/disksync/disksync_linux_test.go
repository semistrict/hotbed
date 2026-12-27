package disksync

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sh(t testing.TB, script string, args ...string) string {
	t.Helper()
	out, err := exec.Command("bash", append([]string{"-euc", script, "bash"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return string(out)
}

// filesystems are those a workspace's disk may be: XFS under the cladefs hotbed
// pins, ext4 under later ones.
var filesystems = []struct{ name, mkfs, options string }{
	{"xfs", "mkfs.xfs -q", "nouuid"},
	{"ext4", "mkfs.ext4 -q", "defaults"},
}

// forks mounts two filesystems of one origin, which populate filled.
func forks(t testing.TB, fs int, size, populate string) (src, dst string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("mounts filesystems: needs root")
	}
	d := t.TempDir()
	src, dst = filepath.Join(d, "src"), filepath.Join(d, "dst")
	t.Cleanup(func() { exec.Command("umount", src, dst).Run() })
	f := filesystems[fs]
	sh(t, `cd "$1"; mkdir src dst; truncate -s "$2" a.img; `+f.mkfs+` a.img; mount -o loop a.img src`, d, size)
	sh(t, "cd \"$1\"\n"+populate, src)
	sh(t, `cd "$1"; umount src; cp --reflink=auto --sparse=always a.img b.img; mount -o "loop,$2" a.img src; mount -o "loop,$2" b.img dst`, d, f.options)
	return src, dst
}

// tree describes all a filesystem holds but inode numbers and ctimes.
func tree(t testing.TB, root string) string {
	t.Helper()
	return sh(t, `cd "$1"
find . -printf '%P %y %m %U:%G %n %T@ %l' \( -type f -printf ' %s' -o -true \) -printf '\n' | sort
find . -type f -print0 | sort -z | xargs -0r sha256sum
getfattr -Rhd -m - . 2>/dev/null || true
find . -type f -links +1 -printf '%i %P\n' | sort | awk '{n[$1]=n[$1]" "$2} END{for(i in n) print "linked:" n[i]}' | sort`, root)
}

func TestSync(t *testing.T) {
	const base = `
mkdir -p keep gone/deep dir2file moved/sub ro
echo same > keep/same; echo old > keep/edited; echo x > gone/deep/f; echo x > dir2file/f
echo m > moved/sub/m; echo f > file2dir; ln -s keep link; echo r > ro/r; chmod 555 ro
head -c 8M /dev/urandom > keep/big; head -c 4M /dev/urandom > keep/holed; head -c 3M /dev/urandom > keep/shrunk
echo pair > p1; ln p1 p2; echo split > s1; ln s1 s2; echo join1 > j1; echo join2 > j2`
	for _, c := range []struct{ name, change string }{
		{"nothing", `true`},
		{"edits", `echo new > keep/edited; printf X | dd of=keep/big bs=1 seek=5000000 conv=notrunc status=none
fallocate -p -o 1M -l 1M keep/holed; truncate -s 1M keep/shrunk; truncate -s 20M keep/sparse; echo end >> keep/sparse`},
		{"same size and mtime", `cp -p keep/edited /tmp/ref; echo NEW > keep/edited; touch -r /tmp/ref keep/edited; rm /tmp/ref`},
		{"removed and created", `rm -r gone; mkdir -p new/a/b; echo n > new/a/b/n; mkfifo new/pipe; mknod new/null c 1 3`},
		{"kinds", `rm -r dir2file; echo f > dir2file; rm file2dir; mkdir file2dir; echo d > file2dir/d; ln -sfn /nowhere link`},
		{"renames", `mv moved renamed; mv keep/same keep/edited`},
		{"links", `echo both > p1; rm s1; echo apart > s1; ln -f j1 j2; ln keep/big another; ln -s x l1; ln l1 l2`},
		{"replaced linked inode", `rm p1 p2; echo one > p1; echo two > p2`},
		{"metadata", `chown 7:8 keep/same; chmod 4755 keep/same; setfattr -n user.a -v b keep/same; chmod 700 keep; chown -h 5:6 link
touch -d 2001-01-01 keep; echo in > ro/in; setfattr -n user.dir -v v ro`},
	} {
		for fs, f := range filesystems {
			t.Run(f.name+"/"+c.name, func(t *testing.T) {
				src, dst := forks(t, fs, "512M", base)
				sh(t, "cd \"$1\"\n"+c.change, src)
				want := tree(t, src)
				st, err := Sync(t.Context(), src, dst)
				if err != nil {
					t.Fatal(err)
				}
				if got := tree(t, dst); got != want {
					t.Fatalf("the target differs from the source\n%s", diff(t, want, got))
				}
				if got := tree(t, src); got != want {
					t.Fatalf("the source changed\n%s", diff(t, want, got))
				}
				t.Logf("%+v", st)
				switch c.name {
				case "nothing":
					if st.Changed+st.Removed+st.Read+st.Written != 0 {
						t.Errorf("copied something of an unchanged disk: %+v", st)
					}
				case "links":
					// A new name of an old file copies no data.
					if st.Written > 100 {
						t.Errorf("wrote %d bytes for new links", st.Written)
					}
				case "edits":
					// One chunk of big's eight, and what is new.
					if st.Written > 3<<20 {
						t.Errorf("wrote %d bytes, more than what changed", st.Written)
					}
				}
			})
		}
	}
}

func diff(t testing.TB, want, got string) string {
	d := t.TempDir()
	os.WriteFile(d+"/want", []byte(want), 0o600)
	os.WriteFile(d+"/got", []byte(got), 0o600)
	out, _ := exec.Command("diff", d+"/want", d+"/got").CombinedOutput()
	return string(bytes.TrimSpace(out))
}

func TestSyncRefusesOtherOrigins(t *testing.T) {
	src, dst := forks(t, 0, "512M", "mkdir sub")
	if _, err := Sync(t.Context(), src, src); err == nil {
		t.Error("synced a filesystem to itself")
	}
	if _, err := Sync(t.Context(), src, filepath.Join(dst, "sub")); err == nil || !strings.Contains(err.Error(), "common origin") {
		t.Errorf("synced to another directory: %v", err)
	}
	sh(t, `mount -t tmpfs none "$1/sub"`, src)
	defer sh(t, `umount "$1/sub"`, src)
	if _, err := Sync(t.Context(), src, dst); err == nil || !strings.Contains(err.Error(), "mounted") {
		t.Errorf("synced across a mount: %v", err)
	}
}

// BenchmarkSync times a disk of many files, of which few changed, first with
// nothing cached and then again.
func BenchmarkSync(b *testing.B) {
	for fs, f := range filesystems {
		b.Run(f.name, func(b *testing.B) {
			src, dst := forks(b, fs, "8G", `for d in $(seq 1000); do mkdir d$d; (cd d$d; seq 300 | split -l 1 -a 3 -); done`)
			for i := 0; b.Loop(); i++ {
				b.StopTimer()
				sh(b, `cd "$1"; for d in $(seq 1 10 1000); do echo "$2" > d$d/xaaa; done; head -c 256M /dev/urandom > "new$2"; sync; echo 3 > /proc/sys/vm/drop_caches`, src, fmt.Sprint(i))
				b.StartTimer()
				start := time.Now()
				st, err := Sync(b.Context(), src, dst)
				if err != nil {
					b.Fatal(err)
				}
				b.Logf("%v %+v", time.Since(start), st)
			}
		})
	}
}
