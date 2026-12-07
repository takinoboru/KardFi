package mobilecore

import (
	"encoding/json"
	"strings"

	"proletarius.local/core/internal/vowifi/carrier"
)

// EntitlementMetadata describes the carrier bundle's GSMA TS.43 / E911 entitlement configuration.
type EntitlementMetadata struct {
	CarrierID                     string `json:"carrier_id"`
	CarrierName                   string `json:"carrier_name"`
	EntitlementURL                string `json:"entitlement_url,omitempty"`
	WiFiCallingWithoutEntitlement bool   `json:"wifi_calling_without_entitlement"`
	EPDG                          string `json:"epdg,omitempty"`
}

// LookupCarrierEntitlement resolves the carrier bundle for a SIM identity JSON and returns its entitlement metadata JSON.
func LookupCarrierEntitlement(simJSON string) string {
	var in struct {
		MCC   string `json:"mcc"`
		MNC   string `json:"mnc"`
		IMSI  string `json:"imsi"`
		ICCID string `json:"iccid"`
		GID1  string `json:"gid1"`
		GID2  string `json:"gid2"`
		SPN   string `json:"spn"`
	}
	_ = json.Unmarshal([]byte(simJSON), &in)
	if strings.TrimSpace(in.MCC) == "" || strings.TrimSpace(in.MNC) == "" {
		return marshalJSON(EntitlementMetadata{})
	}
	profile, err := carrier.ResolveWithError(carrier.SIMIdentity{
		MCC:   in.MCC,
		MNC:   in.MNC,
		IMSI:  in.IMSI,
		ICCID: in.ICCID,
		GID1:  in.GID1,
		GID2:  in.GID2,
		SPN:   in.SPN,
	})
	if err != nil || profile == nil {
		return marshalJSON(EntitlementMetadata{})
	}
	epdg := ""
	if len(profile.EPDGCandidates) > 0 {
		epdg = profile.EPDGCandidates[0]
	}
	return marshalJSON(EntitlementMetadata{
		CarrierID:                     profile.ID,
		CarrierName:                   profile.Name,
		EntitlementURL:                profile.EntitlementURL,
		WiFiCallingWithoutEntitlement: profile.WiFiCallingWithoutEntitlement,
		EPDG:                          epdg,
	})
}
