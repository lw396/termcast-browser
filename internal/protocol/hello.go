package protocol

const Version = 1

type Viewport struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"device_scale_factor,omitzero"`
}

type QUICHint struct {
	Addrs          []string `json:"addrs,omitempty"`
	CertSHA256     string   `json:"cert_sha256,omitempty"`
	OneTimeToken   string   `json:"one_time_token,omitempty"`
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
