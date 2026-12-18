package protocol

import json "encoding/json/v2"

const Version = 1

type Viewport struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"device_scale_factor,omitzero"`
}

type QUICHint struct {
	Addrs        []string `json:"addrs,omitempty"`
	CertSHA256   string   `json:"cert_sha256,omitempty"`
	OneTimeToken string   `json:"one_time_token,omitempty"`
}

type ClientHello struct {
	Version  int      `json:"version"`
	Viewport Viewport `json:"viewport,omitzero"`
	Codecs   []string `json:"codecs,omitempty"`
}

type ServerHello struct {
	Version int       `json:"version"`
	Codec   string    `json:"codec,omitempty"`
	QUIC    *QUICHint `json:"quic,omitzero"`
	Error   string    `json:"error,omitempty"`
}

func (h ClientHello) Marshal() ([]byte, error) {
	return json.Marshal(h)
}

func UnmarshalClientHello(data []byte) (ClientHello, error) {
	var hello ClientHello
	err := json.Unmarshal(data, &hello)
	return hello, err
}

func (h ServerHello) Marshal() ([]byte, error) {
	return json.Marshal(h)
}

func UnmarshalServerHello(data []byte) (ServerHello, error) {
	var hello ServerHello
	err := json.Unmarshal(data, &hello)
	return hello, err
}
