package cicache

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	maxActionResultBytes = 16 << 20
	maxTreeBlobBytes     = 64 << 20
	maxDirectoryWalk     = 10000
)

type reapiDigest struct {
	hash string
	size int64
}

type actionResultRefs struct {
	files    []string
	trees    []string
	rootDirs []string // root_directory_digest when tree_digest is absent
	rootOnly []string // root_directory_digest when tree_digest is also present
}

func validHexDigest(h string) (string, bool) {
	if len(h) != 64 {
		return "", false
	}
	lower := strings.ToLower(h)
	if _, err := hex.DecodeString(lower); err != nil {
		return "", false
	}
	return lower, true
}

func parseDigest(b []byte) (reapiDigest, error) {
	var d reapiDigest
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return d, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			v, n := protowire.ConsumeString(b)
			if n < 0 {
				return d, protowire.ParseError(n)
			}
			d.hash = v
			b = b[n:]
		case num == 2 && typ == protowire.VarintType:
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return d, protowire.ParseError(n)
			}
			d.size = int64(v)
			b = b[n:]
		default:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return d, protowire.ParseError(n)
			}
			b = b[n:]
		}
	}
	if d.size < 0 {
		return d, errors.New("negative digest size")
	}
	if d.size > 0 {
		h, ok := validHexDigest(d.hash)
		if !ok {
			return d, fmt.Errorf("invalid digest hash %q", d.hash)
		}
		d.hash = h
	}
	return d, nil
}

// parseActionResult decodes build.bazel.remote.execution.v2.ActionResult wire
// bytes and returns the non-empty CAS digests referenced by its outputs.
func parseActionResult(b []byte) (actionResultRefs, error) {
	var refs actionResultRefs
	var stdoutRaw, stderrRaw []byte
	var stdoutDigest, stderrDigest reapiDigest
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return refs, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 2 && typ == protowire.BytesType: // repeated OutputFile output_files
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return refs, protowire.ParseError(n)
			}
			b = b[n:]
			d, hasInline, err := parseOutputFile(v)
			if err != nil {
				return refs, err
			}
			if !hasInline && d.size > 0 {
				refs.files = append(refs.files, d.hash)
			}
		case num == 3 && typ == protowire.BytesType: // repeated OutputDirectory output_directories
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return refs, protowire.ParseError(n)
			}
			b = b[n:]
			treeD, rootD, err := parseOutputDirectory(v)
			if err != nil {
				return refs, err
			}
			if treeD.size > 0 {
				refs.trees = append(refs.trees, treeD.hash)
				if rootD.size > 0 {
					refs.rootOnly = append(refs.rootOnly, rootD.hash)
				}
			} else if rootD.size > 0 {
				refs.rootDirs = append(refs.rootDirs, rootD.hash)
			}
		case num == 5 && typ == protowire.BytesType: // bytes stdout_raw
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return refs, protowire.ParseError(n)
			}
			stdoutRaw = v
			b = b[n:]
		case num == 6 && typ == protowire.BytesType: // Digest stdout_digest
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return refs, protowire.ParseError(n)
			}
			b = b[n:]
			d, err := parseDigest(v)
			if err != nil {
				return refs, err
			}
			stdoutDigest = d
		case num == 7 && typ == protowire.BytesType: // bytes stderr_raw
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return refs, protowire.ParseError(n)
			}
			stderrRaw = v
			b = b[n:]
		case num == 8 && typ == protowire.BytesType: // Digest stderr_digest
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return refs, protowire.ParseError(n)
			}
			b = b[n:]
			d, err := parseDigest(v)
			if err != nil {
				return refs, err
			}
			stderrDigest = d
		default:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return refs, protowire.ParseError(n)
			}
			b = b[n:]
		}
	}
	if len(stdoutRaw) == 0 && stdoutDigest.size > 0 {
		refs.files = append(refs.files, stdoutDigest.hash)
	}
	if len(stderrRaw) == 0 && stderrDigest.size > 0 {
		refs.files = append(refs.files, stderrDigest.hash)
	}
	return refs, nil
}

func parseOutputFile(b []byte) (reapiDigest, bool, error) {
	var d reapiDigest
	var hasInline bool
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return d, false, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 2 && typ == protowire.BytesType: // Digest digest
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return d, false, protowire.ParseError(n)
			}
			b = b[n:]
			var err error
			d, err = parseDigest(v)
			if err != nil {
				return d, false, err
			}
		case num == 5 && typ == protowire.BytesType: // bytes contents
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return d, false, protowire.ParseError(n)
			}
			if len(v) > 0 {
				hasInline = true
			}
			b = b[n:]
		default:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return d, false, protowire.ParseError(n)
			}
			b = b[n:]
		}
	}
	return d, hasInline, nil
}

func parseOutputDirectory(b []byte) (treeDigest, rootDigest reapiDigest, err error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return treeDigest, rootDigest, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 3 && typ == protowire.BytesType: // Digest tree_digest
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return treeDigest, rootDigest, protowire.ParseError(n)
			}
			b = b[n:]
			treeDigest, err = parseDigest(v)
			if err != nil {
				return treeDigest, rootDigest, err
			}
		case num == 5 && typ == protowire.BytesType: // Digest root_directory_digest
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return treeDigest, rootDigest, protowire.ParseError(n)
			}
			b = b[n:]
			rootDigest, err = parseDigest(v)
			if err != nil {
				return treeDigest, rootDigest, err
			}
		default:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return treeDigest, rootDigest, protowire.ParseError(n)
			}
			b = b[n:]
		}
	}
	return treeDigest, rootDigest, nil
}

// parseTree decodes build.bazel.remote.execution.v2.Tree and returns every
// non-empty FileNode digest in root and children.
func parseTree(b []byte) ([]string, error) {
	var files []string
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case (num == 1 || num == 2) && typ == protowire.BytesType: // root or children Directory
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return nil, protowire.ParseError(n)
			}
			b = b[n:]
			dirFiles, _, err := parseDirectory(v)
			if err != nil {
				return nil, err
			}
			files = append(files, dirFiles...)
		default:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return nil, protowire.ParseError(n)
			}
			b = b[n:]
		}
	}
	return files, nil
}

// parseDirectory decodes build.bazel.remote.execution.v2.Directory and returns
// its non-empty FileNode and DirectoryNode digests.
func parseDirectory(b []byte) (files, dirs []string, err error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, nil, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType: // repeated FileNode files
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return nil, nil, protowire.ParseError(n)
			}
			b = b[n:]
			d, err := parseNodeDigest(v)
			if err != nil {
				return nil, nil, err
			}
			if d.size > 0 {
				files = append(files, d.hash)
			}
		case num == 2 && typ == protowire.BytesType: // repeated DirectoryNode directories
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return nil, nil, protowire.ParseError(n)
			}
			b = b[n:]
			d, err := parseNodeDigest(v)
			if err != nil {
				return nil, nil, err
			}
			if d.size > 0 {
				dirs = append(dirs, d.hash)
			}
		default:
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return nil, nil, protowire.ParseError(n)
			}
			b = b[n:]
		}
	}
	return files, dirs, nil
}

// parseNodeDigest extracts field 2 (Digest digest) from FileNode or DirectoryNode.
func parseNodeDigest(b []byte) (reapiDigest, error) {
	var d reapiDigest
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return d, protowire.ParseError(n)
		}
		b = b[n:]
		if num == 2 && typ == protowire.BytesType {
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return d, protowire.ParseError(n)
			}
			b = b[n:]
			var err error
			d, err = parseDigest(v)
			if err != nil {
				return d, err
			}
		} else {
			n := protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return d, protowire.ParseError(n)
			}
			b = b[n:]
		}
	}
	return d, nil
}
