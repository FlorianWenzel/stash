package main

// The photos: JPEG files in one directory, each under a random name that
// is also the only key to it.

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// The largest photo a camera may send.
const maxPhoto = 8 << 20

type Photos struct {
	dir string
}

func openPhotos(dir string) (*Photos, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	return &Photos{dir: dir}, nil
}

// isJPEG looks at the first bytes; that is all the checking a photo gets.
func isJPEG(data []byte) bool {
	return bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff})
}

// validPhotoName says whether a name is one Save could have made: 32 hex
// digits and ".jpg", so no dots, slashes or anything else that could lead
// out of the directory.
func validPhotoName(name string) bool {
	stem, isJPG := strings.CutSuffix(name, ".jpg")
	if !isJPG || len(stem) != 32 {
		return false
	}
	for _, c := range stem {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// Save writes a photo and gives the name it got.
func (p *Photos) Save(jpeg []byte) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	name := hex.EncodeToString(random[:]) + ".jpg"
	// Under another name first, so that nobody is served half a photo.
	partial := filepath.Join(p.dir, name+".part")
	if err := os.WriteFile(partial, jpeg, 0o640); err != nil {
		os.Remove(partial)
		return "", err
	}
	if err := os.Rename(partial, filepath.Join(p.dir, name)); err != nil {
		os.Remove(partial)
		return "", err
	}
	return name, nil
}

// Open gives a photo's file.
func (p *Photos) Open(name string) (*os.File, error) {
	if !validPhotoName(name) {
		return nil, errors.New("not a photo's name")
	}
	return os.Open(filepath.Join(p.dir, name))
}

// Delete removes a photo, if there is one of that name.
func (p *Photos) Delete(name string) {
	if validPhotoName(name) {
		os.Remove(filepath.Join(p.dir, name))
	}
}
