package winproc

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
)

// DecodeBytes decodes raw process output into valid UTF-8.
//
// Fast path: if raw is already valid UTF-8, it returns string(raw), "utf-8" with zero conversion.
// If fallbackEnc is "none" (case-insensitive), invalid UTF-8 sequences are replaced with U+FFFD
// and "lossy" is returned.
// When fallbackEnc is empty, the active Windows code page (GetACP / GetOEMCP) is queried.
func DecodeBytes(raw []byte, fallbackEnc string) (decoded string, usedEncoding string) {
	if len(raw) == 0 {
		return "", "utf-8"
	}
	if utf8.Valid(raw) {
		return string(raw), "utf-8"
	}

	encName := strings.ToLower(strings.TrimSpace(fallbackEnc))
	if encName == "none" {
		return strings.ToValidUTF8(string(raw), "\uFFFD"), "lossy"
	}

	var (
		enc   encoding.Encoding
		label string
	)

	if encName != "" {
		enc, label = lookupEncodingByName(encName)
		if enc == nil {
			return strings.ToValidUTF8(string(raw), "\uFFFD"), "lossy"
		}
	} else {
		enc, label = detectDefaultEncoding()
	}

	out, err := enc.NewDecoder().Bytes(raw)
	if err != nil {
		return strings.ToValidUTF8(string(raw), "\uFFFD"), "lossy"
	}
	return string(out), label
}

func lookupEncodingByName(name string) (encoding.Encoding, string) {
	switch name {
	case "gbk", "cp936", "ms936", "gb2312":
		return simplifiedchinese.GBK, "gbk"
	case "gb18030", "cp54936":
		return simplifiedchinese.GB18030, "gb18030"
	case "big5", "cp950", "ms950":
		return traditionalchinese.Big5, "big5"
	case "sjis", "shift-jis", "shift_jis", "shiftjis", "cp932", "ms932":
		return japanese.ShiftJIS, "shift-jis"
	case "euc-kr", "euc_kr", "euckr", "cp949", "ms949":
		return korean.EUCKR, "euc-kr"
	case "cp1252", "windows-1252", "windows1252", "latin1", "iso-8859-1":
		return charmap.Windows1252, "windows-1252"
	case "cp1251", "windows-1251", "windows1251":
		return charmap.Windows1251, "cp1251"
	case "cp437", "ibm437":
		return charmap.CodePage437, "cp437"
	default:
		return nil, ""
	}
}

func lookupEncodingByCodePage(cp uint32) (encoding.Encoding, string) {
	switch cp {
	case 936:
		return simplifiedchinese.GBK, "gbk"
	case 54936:
		return simplifiedchinese.GB18030, "gb18030"
	case 950:
		return traditionalchinese.Big5, "big5"
	case 932:
		return japanese.ShiftJIS, "shift-jis"
	case 949:
		return korean.EUCKR, "euc-kr"
	case 1252:
		return charmap.Windows1252, "windows-1252"
	case 1251:
		return charmap.Windows1251, "cp1251"
	case 437:
		return charmap.CodePage437, "cp437"
	default:
		return nil, ""
	}
}

func detectDefaultEncoding() (encoding.Encoding, string) {
	acp, oemcp := detectSystemCodePage()
	if enc, label := lookupEncodingByCodePage(acp); enc != nil {
		return enc, label
	}
	if enc, label := lookupEncodingByCodePage(oemcp); enc != nil {
		return enc, label
	}
	return charmap.Windows1252, "windows-1252"
}
