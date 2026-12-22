package protocol

import "net/http"

func CheckLm(h http.Header) bool {
	v := h.Get(ProtocolCheckLm)
	if v == "" {
		return true
	}
	if v == FlagOn {
		return true
	}
	return false
}

func CheckEtag(h http.Header) bool {
	v := h.Get(ProtocolCheckETag)
	if v == "" {
		return true
	}
	if v == FlagOn {
		return true
	}
	return false
}
