package contribution

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"path"
	"strings"
	"unicode/utf8"
)

const maxImage = 512 << 10

var errImage = errors.New(
	"use a matching PNG or JPEG in standard base64, at most 512 KiB, 4096 pixels per side and 8 megapixels",
)

func IsImage(name string) bool {
	switch path.Ext(name) {
	case ".png", ".jpg", ".jpeg":
		return true
	}

	return false
}

func IsAsset(name string) bool {
	switch path.Ext(name) {
	case ".sh", ".py", ".js", ".ts", ".sql":
		return true
	}

	return IsImage(name)
}

func AssetBytes(name, content string) ([]byte, error) {
	if !ValidPath(name) || !IsAsset(name) {
		return nil, errors.New("invalid reference file path")
	}

	if IsImage(name) {
		return imageBytes(name, content)
	}

	if strings.TrimSpace(content) == "" || !utf8.ValidString(content) || strings.ContainsAny(content, "\x00\r") {
		return nil, errors.New("use nonempty UTF-8 script source with LF line endings")
	}

	if strings.HasSuffix(content, "\n") {
		return []byte(content), nil
	}

	data := make([]byte, len(content)+1)
	copy(data, content)
	data[len(content)] = '\n'

	return data, nil
}

func imageBytes(name, content string) ([]byte, error) {
	if len(content) > base64.StdEncoding.EncodedLen(maxImage) || strings.ContainsAny(content, "\r\n") {
		return nil, errImage
	}

	data, err := base64.StdEncoding.Strict().DecodeString(content)
	if err != nil || len(data) > maxImage {
		return nil, errImage
	}

	format := "jpeg"
	if path.Ext(name) == ".png" {
		format = "png"
	} else if !bytes.HasSuffix(data, []byte{0xff, 0xd9}) {
		return nil, errImage
	}

	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || kind != format || cfg.Width > 4096 || cfg.Height > 4096 || cfg.Width*cfg.Height > 8_000_000 {
		return nil, errImage
	}

	// A plausible header is not enough for a reviewer to see the complete attachment.
	decode := jpeg.Decode
	if format == "png" {
		decode = png.Decode
	}

	r := bytes.NewReader(data)
	if _, err := decode(r); err != nil || r.Len() != 0 {
		return nil, errImage
	}

	return data, nil
}
