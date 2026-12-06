package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime/multipart"
	"net/mail"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
	"golang.org/x/image/draw"
)

const (
	formLimit         = 64 << 10
	avatarLimit       = 2 << 20
	fullAvatarLimit   = 5 << 20
	registrationLimit = avatarLimit + formLimit
	postImageLimit    = 5 << 20
	postUploadLimit   = postImageLimit + formLimit
)

var handlePattern = regexp.MustCompile(`^[a-z0-9_]{3,30}$`)

func validEmail(value string) bool {
	if len(value) > 254 || strings.IndexFunc(value, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return false
	}
	address, err := mail.ParseAddress(value)
	return err == nil && address.Address == value && address.Name == ""
}

func validText(value string, min, max int) bool {
	length := utf8.RuneCountInString(value)
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) && length >= min && length <= max
}

func hashPassword(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 2, 19*1024, 1, 32)
}

func matchesPassword(password string, salt, hash []byte) bool {
	return subtle.ConstantTimeCompare(hashPassword(password, salt), hash) == 1
}

func newToken() (string, []byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(raw)
	return base64.RawURLEncoding.EncodeToString(raw), sum[:], nil
}

func tokenDigest(token string) []byte {
	if len(token) != base64.RawURLEncoding.EncodedLen(32) {
		return nil
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 32 {
		return nil
	}
	sum := sha256.Sum256(raw)
	return sum[:]
}

type avatarImages struct {
	Thumbnail []byte
	Full      []byte
}

func uploadedAvatar(files []*multipart.FileHeader) (avatarImages, error) {
	if len(files) == 0 {
		return avatarImages{}, nil
	}
	if len(files) != 1 {
		return avatarImages{}, errors.New("Можно загрузить только одно изображение.")
	}
	file, err := files[0].Open()
	if err != nil {
		return avatarImages{}, errors.New("Не удалось прочитать файл аватара.")
	}
	defer file.Close()
	avatar, err := normalizeAvatar(file)
	if err != nil {
		return avatarImages{}, errors.New("Загрузите изображение JPEG или PNG до 2 МиБ и 4 мегапикселей.")
	}
	return avatar, nil
}

func normalizeAvatar(source io.Reader) (avatarImages, error) {
	img, err := decodeImage(source, avatarLimit, 4_000_000)
	if err != nil {
		return avatarImages{}, err
	}
	thumbnail, err := encodeImage(img, avatarLimit, 512)
	if err != nil {
		return avatarImages{}, err
	}
	avatar := avatarImages{Thumbnail: thumbnail}
	edge := max(img.Bounds().Dx(), img.Bounds().Dy())
	if edge > 512 {
		avatar.Full, err = encodeImage(img, fullAvatarLimit, edge)
	}
	return avatar, err
}

func normalizeImage(source io.Reader, byteLimit, pixelLimit, edgeLimit int) ([]byte, error) {
	img, err := decodeImage(source, byteLimit, pixelLimit)
	if err != nil {
		return nil, err
	}
	return encodeImage(img, byteLimit, edgeLimit)
}

func decodeImage(source io.Reader, byteLimit, pixelLimit int) (image.Image, error) {
	raw, err := io.ReadAll(io.LimitReader(source, int64(byteLimit)+1))
	if err != nil || len(raw) > byteLimit {
		return nil, errors.New("image exceeds upload limit")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (format != "jpeg" && format != "png") || cfg.Width < 1 ||
		cfg.Height < 1 || cfg.Width > pixelLimit/cfg.Height {
		return nil, errors.New("invalid image format or dimensions")
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, errors.New("invalid image")
	}
	return img, nil
}

func encodeImage(img image.Image, byteLimit, edgeLimit int) ([]byte, error) {
	width, height := img.Bounds().Dx(), img.Bounds().Dy()
	largest := max(width, height)
	if largest > edgeLimit {
		width = max(1, width*edgeLimit/largest)
		height = max(1, height*edgeLimit/largest)
	}
	preview := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.ApproxBiLinear.Scale(preview, preview.Bounds(), img, img.Bounds(), draw.Src, nil)
	var output bytes.Buffer
	if err := jpeg.Encode(&output, preview, &jpeg.Options{Quality: 85}); err != nil {
		return nil, err
	}
	if output.Len() > byteLimit {
		return nil, errors.New("encoded image exceeds upload limit")
	}
	return output.Bytes(), nil
}
