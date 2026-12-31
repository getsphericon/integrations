// Package proto identifies the wire contract by its source, the .proto files of this directory.
package proto

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
)

//go:embed integration
var sources embed.FS

// Digest is the same in two programs exactly when they were built from the same .proto files. It is taken from the
// source, comments included, and not from the generated code or its descriptors, whose bytes depend on the versions
// of the generators and of the Protobuf module that a program has.
func Digest() string { return digest(sources) }

// digest is made as golang.org/x/mod/sumdb/dirhash makes its own, which is in base64: the path of a gRPC method takes
// no slash.
func digest(files fs.FS) string {
	sum := sha256.New()
	err := fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		source, err := fs.ReadFile(files, path)
		sum.Write(fmt.Appendf(nil, "%x  %s\n", sha256.Sum256(source), path))
		return err
	})
	if err != nil {
		// The files are in the program itself.
		panic(err)
	}
	return hex.EncodeToString(sum.Sum(nil)[:8])
}
