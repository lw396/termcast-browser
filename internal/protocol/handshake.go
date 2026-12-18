package protocol

const Version = 1

type Viewport struct {
	Width             int     `json:"width"`
	Height            int     `json:"height"`
	DeviceScaleFactor float64 `json:"device_scale_factor,omitzero"`
}

type HandshakeRequest struct {
	Version  int      `json:"version"`
	OfferSDP string   `json:"offer_sdp"`
	Viewport Viewport `json:"viewport,omitzero"`
	Codecs   []string `json:"codecs,omitempty"`
}

type HandshakeResponse struct {
	Version   int    `json:"version"`
	AnswerSDP string `json:"answer_sdp,omitempty"`
	Codec     string `json:"codec,omitempty"`
	Error     string `json:"error,omitempty"`
}
