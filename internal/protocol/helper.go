package protocol

import "net/http"

func CheckLm(h http.Header) bool {
	v := h.Get(ProtocolCheckLm)
	if v != "" && v == FlagOff {
		return false
	}
	return true
}

func CheckEtag(h http.Header) bool {
	v := h.Get(ProtocolCheckETag)
	if v != "" && v == FlagOff {
		return false
	}
	return true
}
