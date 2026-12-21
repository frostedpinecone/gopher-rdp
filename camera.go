package rdp

import "github.com/frostedpinecone/gopher-rdp/protocol/rdpecam"

// CameraHandler returns the RDPECAM handler, or nil if camera is not enabled.
func (c *Client) CameraHandler() *rdpecam.Handler {
	return loadHandler(c, &c.rdpecamHandler)
}

// SendCameraSample delivers an H.264 NAL unit from the browser to the
// RDPECAM handler.
func (c *Client) SendCameraSample(nalData []byte) {
	camera := loadHandler(c, &c.rdpecamHandler)
	if camera != nil {
		camera.SendSample(nalData)
	}
}
