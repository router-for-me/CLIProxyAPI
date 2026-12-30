package helps

import (
	"bufio"
	"errors"
	"io"
	"strings"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

const (
	docScannerBufSize        = 16 << 10
	docScannerMaxSmallString = 64 << 10
)

var errDocScanInvalid = errors.New("invalid json")

type docJSONScanner struct {
	br *bufio.Reader
}

func newDocJSONScanner(r io.Reader) *docJSONScanner {
	return &docJSONScanner{br: bufio.NewReaderSize(r, docScannerBufSize)}
}

func (s *docJSONScanner) skipSpace() (byte, error) {
	for {
		b, errRead := s.br.ReadByte()
		if errRead != nil {
			return 0, errRead
		}
		if !isJSONSpace(b) {
			return b, nil
		}
	}
}

// skipString skips the remainder of a JSON string whose opening '"' has already been consumed.
func (s *docJSONScanner) skipString() error {
	for {
		chunk, errSlice := s.br.ReadSlice('"')
		if errSlice == nil {
			bs := 0
			for i := len(chunk) - 2; i >= 0 && chunk[i] == '\\'; i-- {
				bs++
			}
			if bs%2 == 0 {
				return nil
			}
			continue
		}
		if errSlice == bufio.ErrBufferFull {
			bs := 0
			for i := len(chunk) - 1; i >= 0 && chunk[i] == '\\'; i-- {
				bs++
			}
			if bs%2 == 1 {
				if _, errByte := s.br.ReadByte(); errByte != nil {
					return errByte
				}
			}
			continue
		}
		return errSlice
	}
}

// readSmallString reads a JSON string whose opening '"' has already been consumed.
// If the raw string exceeds maxBytes, the remainder is skipped without allocating
// and truncated is returned as true.
func (s *docJSONScanner) readSmallString(maxBytes int) (value string, truncated bool, err error) {
	var raw []byte
	hasEscape := false
	escaped := false
	for {
		b, errRead := s.br.ReadByte()
		if errRead != nil {
			return "", false, errRead
		}
		if escaped {
			escaped = false
			if len(raw) < maxBytes {
				raw = append(raw, b)
			} else {
				if errSkip := s.skipString(); errSkip != nil {
					return "", false, errSkip
				}
				return "", true, nil
			}
			continue
		}
		if b == '"' {
			if !hasEscape {
				return string(raw), false, nil
			}
			quoted := make([]byte, 0, len(raw)+2)
			quoted = append(quoted, '"')
			quoted = append(quoted, raw...)
			quoted = append(quoted, '"')
			return strings.Clone(ojson.ParseBytes(quoted).String()), false, nil
		}
		if b == '\\' {
			hasEscape = true
			escaped = true
		}
		if len(raw) < maxBytes {
			raw = append(raw, b)
		} else {
			if escaped {
				if _, errNext := s.br.ReadByte(); errNext != nil {
					return "", false, errNext
				}
			}
			if errSkip := s.skipString(); errSkip != nil {
				return "", false, errSkip
			}
			return "", true, nil
		}
	}
}

// skipValue skips a JSON value whose first non-whitespace byte is first.
func (s *docJSONScanner) skipValue(first byte) error {
	switch first {
	case '"':
		return s.skipString()
	case '{', '[':
		depth := 1
		for depth > 0 {
			b, errRead := s.br.ReadByte()
			if errRead != nil {
				return errRead
			}
			switch b {
			case '"':
				if errSkip := s.skipString(); errSkip != nil {
					return errSkip
				}
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
		return nil
	default:
		// Primitive token (number, true, false, null): advance until delimiter or EOF.
		for {
			b, errRead := s.br.ReadByte()
			if errRead == io.EOF {
				return nil
			}
			if errRead != nil {
				return errRead
			}
			if b == ',' || b == '}' || b == ']' || isJSONSpace(b) {
				return s.br.UnreadByte()
			}
		}
	}
}

// scanObjectEntries streams key/value entries of a JSON object whose opening '{' has already been consumed.
// The callback receives each decoded key (or truncated=true for oversized keys) and the first byte of its value,
// and MUST either consume that value or return stop=true to abort scanning early.
func (s *docJSONScanner) scanObjectEntries(onEntry func(key string, truncated bool, valFirst byte) (stop bool, err error)) error {
	b, errSpace := s.skipSpace()
	if errSpace != nil {
		return errSpace
	}
	if b == '}' {
		return nil
	}
	for {
		if b != '"' {
			return errDocScanInvalid
		}
		key, truncated, errKey := s.readSmallString(docScannerMaxSmallString)
		if errKey != nil {
			return errKey
		}
		colon, errColon := s.skipSpace()
		if errColon != nil {
			return errColon
		}
		if colon != ':' {
			return errDocScanInvalid
		}
		valFirst, errVal := s.skipSpace()
		if errVal != nil {
			return errVal
		}
		stop, errCB := onEntry(key, truncated, valFirst)
		if errCB != nil {
			return errCB
		}
		if stop {
			return nil
		}
		sep, errSep := s.skipSpace()
		if errSep != nil {
			return errSep
		}
		if sep == '}' {
			return nil
		}
		if sep != ',' {
			return errDocScanInvalid
		}
		b, errSpace = s.skipSpace()
		if errSpace != nil {
			return errSpace
		}
	}
}

func withDocScanner(doc *ojson.Doc, fn func(*docJSONScanner) error) error {
	if doc == nil || doc.Len() == 0 {
		return nil
	}
	body := NewOJSONDocBody(doc)
	defer func() {
		if errClose := body.Close(); errClose != nil {
			log.Errorf("ojson doc scanner: close body error: %v", errClose)
		}
	}()
	return fn(newDocJSONScanner(body))
}

func docTopLevelKeysUnique(doc *ojson.Doc, fields ...string) (bool, error) {
	if doc == nil || doc.Len() == 0 || len(fields) == 0 {
		return true, nil
	}
	unique := true
	seen := make([]bool, len(fields))
	errScan := withDocScanner(doc, func(s *docJSONScanner) error {
		first, errFirst := s.skipSpace()
		if errFirst == io.EOF {
			return nil
		}
		if errFirst != nil {
			return errFirst
		}
		if first != '{' {
			return nil
		}
		return s.scanObjectEntries(func(key string, truncated bool, valFirst byte) (bool, error) {
			if !truncated {
				for i, field := range fields {
					if key == field {
						if seen[i] {
							unique = false
							return true, nil
						}
						seen[i] = true
						break
					}
				}
			}
			return false, s.skipValue(valFirst)
		})
	})
	return unique, errScan
}

func docHasCodexSessionInstructionMarker(doc *ojson.Doc) (bool, error) {
	if doc == nil || doc.Len() == 0 {
		return false, nil
	}
	found := false
	errScan := withDocScanner(doc, func(s *docJSONScanner) error {
		first, errFirst := s.skipSpace()
		if errFirst == io.EOF {
			return nil
		}
		if errFirst != nil {
			return errFirst
		}
		if first != '{' {
			return nil
		}
		return s.scanObjectEntries(func(key string, truncated bool, valFirst byte) (bool, error) {
			if truncated || key != "client_metadata" || valFirst != '{' {
				return false, s.skipValue(valFirst)
			}
			errObj := s.scanObjectEntries(func(k string, kTrunc bool, vFirst byte) (bool, error) {
				if !kTrunc && k == codexSessionInstructionMarker {
					found = true
					return true, nil
				}
				return false, s.skipValue(vFirst)
			})
			return found, errObj
		})
	})
	return found, errScan
}

// docExtractLastConfigurationUpdateEffort streams doc to extract the last non-empty
// reasoning.effort string (or "persistent" when reasoning.experimental.persistent.deadline
// is a non-empty string and reasoning.effort is absent or empty) from input items with
// type == "configuration_update", skipping large input payloads in O(1) memory.
func docExtractLastConfigurationUpdateEffort(doc *ojson.Doc) string {
	if doc == nil || doc.Len() == 0 {
		return ""
	}
	lastEffort := ""
	_ = withDocScanner(doc, func(s *docJSONScanner) error {
		first, errFirst := s.skipSpace()
		if errFirst != nil || first != '{' {
			return errFirst
		}
		return s.scanObjectEntries(func(key string, truncated bool, valFirst byte) (bool, error) {
			if truncated || key != "input" {
				return false, s.skipValue(valFirst)
			}
			if valFirst != '[' {
				return true, nil
			}
			elemFirst, errElem := s.skipSpace()
			if errElem != nil {
				return true, errElem
			}
			if elemFirst == ']' {
				return true, nil
			}
			for {
				if elemFirst == '{' {
					var (
						itemType              string
						hasType               bool
						effort                string
						hasEffort             bool
						persistentDeadline    string
						hasPersistentDeadline bool
					)
					errItem := s.scanObjectEntries(func(ik string, ikTrunc bool, ivFirst byte) (bool, error) {
						if !ikTrunc && ik == "type" && !hasType {
							hasType = true
							if ivFirst == '"' {
								val, vTrunc, errStr := s.readSmallString(docScannerMaxSmallString)
								if errStr != nil {
									return true, errStr
								}
								if !vTrunc {
									itemType = val
								}
								return false, nil
							}
							return false, s.skipValue(ivFirst)
						}
						if !ikTrunc && ik == "reasoning" && (!hasEffort || !hasPersistentDeadline) {
							if ivFirst == '{' {
								return false, s.scanObjectEntries(func(rk string, rkTrunc bool, rvFirst byte) (bool, error) {
									if !rkTrunc && rk == "effort" && !hasEffort {
										hasEffort = true
										if rvFirst == '"' {
											val, vTrunc, errStr := s.readSmallString(docScannerMaxSmallString)
											if errStr != nil {
												return true, errStr
											}
											if !vTrunc {
												effort = val
											}
											return false, nil
										}
										return false, s.skipValue(rvFirst)
									}
									if !rkTrunc && rk == "experimental" && !hasPersistentDeadline && rvFirst == '{' {
										return false, s.scanObjectEntries(func(ek string, ekTrunc bool, evFirst byte) (bool, error) {
											if !ekTrunc && ek == "persistent" && !hasPersistentDeadline && evFirst == '{' {
												return false, s.scanObjectEntries(func(pk string, pkTrunc bool, pvFirst byte) (bool, error) {
													if !pkTrunc && pk == "deadline" && !hasPersistentDeadline {
														hasPersistentDeadline = true
														if pvFirst == '"' {
															val, vTrunc, errStr := s.readSmallString(docScannerMaxSmallString)
															if errStr != nil {
																return true, errStr
															}
															if !vTrunc {
																persistentDeadline = val
															}
															return false, nil
														}
														return false, s.skipValue(pvFirst)
													}
													return false, s.skipValue(pvFirst)
												})
											}
											return false, s.skipValue(evFirst)
										})
									}
									return false, s.skipValue(rvFirst)
								})
							}
							return false, s.skipValue(ivFirst)
						}
						return false, s.skipValue(ivFirst)
					})
					if errItem != nil {
						return true, errItem
					}
					if itemType == "configuration_update" {
						if normalized := strings.ToLower(strings.TrimSpace(effort)); normalized != "" {
							lastEffort = normalized
						} else if strings.TrimSpace(persistentDeadline) != "" {
							lastEffort = "persistent"
						}
					}
				} else if errSkip := s.skipValue(elemFirst); errSkip != nil {
					return true, errSkip
				}
				sep, errSep := s.skipSpace()
				if errSep != nil {
					return true, errSep
				}
				if sep == ']' {
					return true, nil
				}
				if sep != ',' {
					return true, errDocScanInvalid
				}
				elemFirst, errElem = s.skipSpace()
				if errElem != nil {
					return true, errElem
				}
			}
		})
	})
	return lastEffort
}

// scanToolTypesArray scans a JSON tools array whose opening '[' has already been
// consumed, reporting whether it contains any image_generation tool and whether it
// contains any other tool entry, in O(1) memory regardless of schema size.
func (s *docJSONScanner) scanToolTypesArray() (hasImageGen, hasOther bool, err error) {
	elemFirst, errElem := s.skipSpace()
	if errElem != nil {
		return false, false, errElem
	}
	if elemFirst == ']' {
		return false, false, nil
	}
	for {
		if elemFirst == '{' {
			var (
				toolType string
				hasType  bool
			)
			errTool := s.scanObjectEntries(func(tk string, tkTrunc bool, tvFirst byte) (bool, error) {
				if !tkTrunc && tk == "type" && !hasType {
					hasType = true
					if tvFirst == '"' {
						val, vTrunc, errStr := s.readSmallString(docScannerMaxSmallString)
						if errStr != nil {
							return true, errStr
						}
						if !vTrunc {
							toolType = val
						}
						return false, nil
					}
					return false, s.skipValue(tvFirst)
				}
				return false, s.skipValue(tvFirst)
			})
			if errTool != nil {
				return hasImageGen, hasOther, errTool
			}
			if strings.TrimSpace(toolType) == "image_generation" {
				hasImageGen = true
			} else {
				hasOther = true
			}
		} else {
			if errSkip := s.skipValue(elemFirst); errSkip != nil {
				return hasImageGen, hasOther, errSkip
			}
			hasOther = true
		}
		sep, errSep := s.skipSpace()
		if errSep != nil {
			return hasImageGen, hasOther, errSep
		}
		if sep == ']' {
			return hasImageGen, hasOther, nil
		}
		if sep != ',' {
			return hasImageGen, hasOther, errDocScanInvalid
		}
		elemFirst, errElem = s.skipSpace()
		if errElem != nil {
			return hasImageGen, hasOther, errElem
		}
	}
}

// docScanAdditionalToolKinds streams doc to inspect tool types declared by any input
// item with type == "additional_tools" without materializing the full input array.
func docScanAdditionalToolKinds(doc *ojson.Doc) (hasImageGen, hasOther bool) {
	if doc == nil || doc.Len() == 0 {
		return false, false
	}
	_ = withDocScanner(doc, func(s *docJSONScanner) error {
		first, errFirst := s.skipSpace()
		if errFirst != nil || first != '{' {
			return errFirst
		}
		return s.scanObjectEntries(func(key string, truncated bool, valFirst byte) (bool, error) {
			if truncated || key != "input" {
				return false, s.skipValue(valFirst)
			}
			if valFirst != '[' {
				return true, nil
			}
			elemFirst, errElem := s.skipSpace()
			if errElem != nil {
				return true, errElem
			}
			if elemFirst == ']' {
				return true, nil
			}
			for {
				if elemFirst == '{' {
					var (
						itemType     string
						hasType      bool
						hasTools     bool
						itemImageGen bool
						itemOther    bool
					)
					errItem := s.scanObjectEntries(func(ik string, ikTrunc bool, ivFirst byte) (bool, error) {
						if !ikTrunc && ik == "type" && !hasType {
							hasType = true
							if ivFirst == '"' {
								val, vTrunc, errStr := s.readSmallString(docScannerMaxSmallString)
								if errStr != nil {
									return true, errStr
								}
								if !vTrunc {
									itemType = val
								}
								return false, nil
							}
							return false, s.skipValue(ivFirst)
						}
						if !ikTrunc && ik == "tools" && !hasTools {
							hasTools = true
							if ivFirst == '[' && (!hasType || strings.TrimSpace(itemType) == "additional_tools") {
								img, other, errTools := s.scanToolTypesArray()
								if errTools != nil {
									return true, errTools
								}
								itemImageGen = img
								itemOther = other
								return false, nil
							}
							return false, s.skipValue(ivFirst)
						}
						return false, s.skipValue(ivFirst)
					})
					if errItem != nil {
						return true, errItem
					}
					if strings.TrimSpace(itemType) == "additional_tools" {
						hasImageGen = hasImageGen || itemImageGen
						hasOther = hasOther || itemOther
					}
				} else if errSkip := s.skipValue(elemFirst); errSkip != nil {
					return true, errSkip
				}
				sep, errSep := s.skipSpace()
				if errSep != nil {
					return true, errSep
				}
				if sep == ']' {
					return true, nil
				}
				if sep != ',' {
					return true, errDocScanInvalid
				}
				elemFirst, errElem = s.skipSpace()
				if errElem != nil {
					return true, errElem
				}
			}
		})
	})
	return hasImageGen, hasOther
}
