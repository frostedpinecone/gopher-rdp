package display

// ClipboardRequester asks the remote session for its clipboard's text or
// image, as [rdp.Client] does.
type ClipboardRequester interface {
	RequestClipboard() error
	RequestClipboardImage() error
}

// FetchRemoteClipboard requests what a viewer puts on the local clipboard
// after a remote copy: the text when the copy offers text, and the image
// only when it offers none and images is true. A local clipboard written
// with the text and then the image would keep only the image.
func FetchRemoteClipboard(r ClipboardRequester, hasText, hasImage, images bool) error {
	switch {
	case hasText:
		return r.RequestClipboard()
	case hasImage && images:
		return r.RequestClipboardImage()
	}
	return nil
}
