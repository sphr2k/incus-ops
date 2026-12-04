package policy

import (
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// ReadFile takes a bounded snapshot of one regular file within a volume.
func ReadFile(root *os.Root, name string, limit int64) ([]byte, error) {
	for range 2 {
		data, err := readFile(root, name, limit)
		if !errors.Is(err, errReplaced) {
			return data, err
		}
	}
	return nil, ErrMalformed
}

var errReplaced = errors.New("file replaced while opening")

func readFile(root *os.Root, name string, limit int64) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, ErrMalformed
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, errReplaced
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrMalformed
	}
	return data, nil
}

// WriteFile commits a complete document and makes the replacement durable.
func WriteFile(root *os.Root, name string, data []byte, mode os.FileMode) error {
	if filepath.Base(name) != name || name == "." {
		return ErrMalformed
	}
	tempName := "." + name + "." + rand.Text()
	file, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tempName) }()
	_, writeErr := file.Write(data)
	if writeErr != nil {
		return errors.Join(writeErr, file.Close())
	}
	if err := file.Chmod(mode); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := root.Rename(tempName, name); err != nil {
		return err
	}
	return syncDirectory(root)
}

func RemoveFile(root *os.Root, name string) error {
	if err := root.Remove(name); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return syncDirectory(root)
}

func syncDirectory(root *os.Root) error {
	directory, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}

func ReadBundle(root *os.Root) (Snapshot, error) {
	raw, err := ReadFile(root, BundleFile, MaxBundleSize)
	if err != nil {
		return Snapshot{}, err
	}
	return DecodeBundle(raw)
}

func Publish(root *os.Root, bundle Bundle) (Revision, error) {
	raw, revision, err := bundle.Encode()
	if err != nil {
		return Revision{}, err
	}
	if err := WriteFile(root, BundleFile, raw, 0o644); err != nil {
		return Revision{}, err
	}
	return revision, nil
}

func ReadAck(root *os.Root) (Ack, error) {
	var ack Ack
	raw, err := ReadFile(root, AckFile, MaxBundleSize)
	if err != nil {
		return ack, err
	}
	if err := DecodeStrict(raw, &ack); err != nil {
		return Ack{}, err
	}
	if !ack.valid() {
		return Ack{}, ErrMalformed
	}
	return ack, nil
}
