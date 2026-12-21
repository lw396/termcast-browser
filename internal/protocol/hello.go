package protocol

import json "encoding/json/v2"

const Version = 1

type Viewport struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"device_scale_factor,omitzero"`
}

type QUICBootstrap struct {
	Addrs      []string `json:"addrs,omitempty"`
	Port       int      `json:"port,omitzero"`
	SPKISHA256 string   `json:"spki_sha256,omitempty"`
	Token      string   `json:"token,omitempty"`
}

type ClientHello struct {
	Version       int      `json:"version"`
	Viewport      Viewport `json:"viewport,omitzero"`
	Codecs        []string `json:"codecs,omitempty"`
	QUIC          bool     `json:"quic,omitzero"`
	SSHConnection string   `json:"ssh_connection,omitempty"`
	Quality         string   `json:"quality,omitempty"`
	IdleLossless    bool     `json:"idle_lossless,omitzero"`
	TileDiff        bool     `json:"tile_diff,omitzero"`
	NetworkFeedback bool     `json:"network_feedback,omitzero"`
}

type ServerHello struct {
	Version         int            `json:"version"`
	Codec           string         `json:"codec,omitempty"`
	Error           string         `json:"error,omitempty"`
	QUIC            *QUICBootstrap `json:"quic,omitzero"`
	IdleLossless    bool           `json:"idle_lossless,omitzero"`
	TileDiff        bool           `json:"tile_diff,omitzero"`
	NetworkFeedback bool           `json:"network_feedback,omitzero"`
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
