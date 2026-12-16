package dns

import (
	"net"
	"strings"
)

type Result struct {
	Domain      string `json:"domain"`
	HasMX       bool   `json:"has_mx"`
	HasSPF      bool   `json:"has_spf"`
	SPFRecord   string `json:"spf_record,omitempty"`
	HasDMARC    bool   `json:"has_dmarc"`
	DMARCRecord string `json:"dmarc_record,omitempty"`
	Healthy     bool   `json:"healthy"`
}

type Checker struct{}

func NewChecker() *Checker {
	return &Checker{}
}

func (c *Checker) Check(domain string) Result {
	clean := strings.TrimSpace(domain)
	res := Result{Domain: clean}

	if mxRecords, err := net.LookupMX(clean); err == nil && len(mxRecords) > 0 {
		res.HasMX = true
	}

	if txtRecords, err := net.LookupTXT(clean); err == nil {
		for _, txt := range txtRecords {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(txt)), "v=spf1") {
				res.HasSPF = true
				res.SPFRecord = txt
				break
			}
		}
	}

	if dmarcRecords, err := net.LookupTXT("_dmarc." + clean); err == nil {
		for _, txt := range dmarcRecords {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(txt)), "v=dmarc1") {
				res.HasDMARC = true
				res.DMARCRecord = txt
				break
			}
		}
	}

	res.Healthy = res.HasMX && res.HasSPF && res.HasDMARC
	return res
}
