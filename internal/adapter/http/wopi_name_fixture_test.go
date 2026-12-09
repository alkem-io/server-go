package http

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const wopiUTF7Base64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
const wopiUTF7Direct = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789'(),-./:? !\"#$%&*;<=>@[]^_`{|}\t\r\n"

var errWOPIName = errors.New("invalid UTF-7 WOPI filename")

func decodeWOPIName(encoded string) (string, error) {
	var name strings.Builder
	for position := 0; position < len(encoded); {
		value := encoded[position]
		if value != '+' {
			if !strings.ContainsRune(wopiUTF7Direct, rune(value)) {
				return "", errWOPIName
			}
			name.WriteByte(value)
			position++
			continue
		}
		position++
		if position < len(encoded) && encoded[position] == '-' {
			name.WriteByte('+')
			position++
			continue
		}
		start := position
		for position < len(encoded) && strings.ContainsRune(wopiUTF7Base64, rune(encoded[position])) {
			position++
		}
		if err := appendWOPINameShift(&name, encoded[start:position]); err != nil {
			return "", err
		}
		if position < len(encoded) && encoded[position] == '-' {
			position++
		}
	}
	return name.String(), nil
}

func appendWOPINameShift(name *strings.Builder, encoded string) error {
	data, err := base64.RawStdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(data) == 0 || len(data)%2 != 0 {
		return errWOPIName
	}
	units := make([]uint16, len(data)/2)
	for i := range units {
		units[i] = binary.BigEndian.Uint16(data[2*i:])
	}
	for i := 0; i < len(units); i++ {
		if utf16.IsSurrogate(rune(units[i])) {
			if i+1 == len(units) || utf16.DecodeRune(rune(units[i]), rune(units[i+1])) == utf8.RuneError {
				return errWOPIName
			}
			i++
		}
	}
	name.WriteString(string(utf16.Decode(units)))
	return nil
}
