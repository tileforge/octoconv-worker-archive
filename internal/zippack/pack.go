package zippack

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"strings"
)

const maxMembers = 32

type Member struct {
	Name string
	Body io.Reader
}

func Validate(names []string) error {
	if len(names) == 0 || len(names) > maxMembers {
		return errors.New("zippack: member count")
	}
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if err := validateName(name); err != nil {
			return err
		}
		if _, ok := seen[name]; ok {
			return errors.New("zippack: duplicate member name")
		}
		seen[name] = struct{}{}
	}
	return nil
}

func validateName(name string) error {
	if name == "" || strings.Contains(name, `\`) || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return errors.New("zippack: hostile member name")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return errors.New("zippack: hostile member name")
		}
	}
	parts := strings.Split(name, "/")
	for i, part := range parts {
		if part == "" || part == "." || part == ".." || len(part) > 255 {
			return errors.New("zippack: hostile member name")
		}
		if i == 0 && drivePrefix(part) {
			return errors.New("zippack: hostile member name")
		}
	}
	return nil
}

func drivePrefix(part string) bool {
	if len(part) < 2 || part[1] != ':' {
		return false
	}
	c := part[0]
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func Pack(w io.Writer, members []Member) error {
	names := make([]string, len(members))
	for i, member := range members {
		if member.Body == nil {
			return errors.New("zippack: missing member body")
		}
		names[i] = member.Name
	}
	if err := Validate(names); err != nil {
		return err
	}

	zw := zip.NewWriter(w)
	for _, member := range members {
		hdr := &zip.FileHeader{
			Name:   member.Name,
			Method: zip.Store,
		}
		hdr.SetMode(0o644)
		dst, createErr := zw.CreateHeader(hdr)
		if createErr != nil {
			closeErr := zw.Close()
			return errors.Join(fmt.Errorf("zippack: create header: %w", createErr), closeErr)
		}
		if _, copyErr := io.Copy(dst, member.Body); copyErr != nil {
			closeErr := zw.Close()
			return errors.Join(fmt.Errorf("zippack: copy member: %w", copyErr), closeErr)
		}
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("zippack: close: %w", err)
	}
	return nil
}
