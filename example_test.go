package rdp_test

import (
	"fmt"
	"log"

	rdp "github.com/frostedpinecone/gopher-rdp"
)

// ExampleDefaultOptions inspects the initial display settings offline.
func ExampleDefaultOptions() {
	opts := rdp.DefaultOptions()
	fmt.Printf("%dx%d at %d bpp\n", opts.Width, opts.Height, opts.Depth)
	// Output: 1600x900 at 32 bpp
}

// ExampleNewClient prepares a session without dialing a server.
func ExampleNewClient() {
	opts := rdp.DefaultOptions()
	opts.Host = "desktop.example.org"
	opts.RequireNLA = true
	opts.SingleAuthAttempt = true

	client, err := rdp.NewClient(opts)
	if err != nil {
		log.Print(err)

		return
	}

	fmt.Println(client.State())

	if errClose := client.Close(); errClose != nil {
		log.Print(errClose)
	}
	// Output: Disconnected
}

// ExampleClient_Connect waits for final shutdown across up to three
// reconnect attempts per connection loss.
// Supply a trusted host and a certificate verifier before real use.
func ExampleClient_Connect() { //nolint:testableexamples // connecting needs a server, so the example is compiled but not run
	opts := rdp.DefaultOptions()
	opts.Host = "desktop.example.org"
	opts.Clipboard = false
	opts.AutoReconnect = true
	opts.MaxReconnectAttempts = 3

	client, err := rdp.NewClient(opts)
	if err != nil {
		log.Print(err)

		return
	}

	defer func() {
		if errClose := client.Close(); errClose != nil {
			log.Print(errClose)
		}
	}()

	client.OnBitmap(func(update *rdp.BitmapUpdate) {
		fmt.Printf("Updated %dx%d pixels\n", update.Width, update.Height)
	})
	client.OnDisconnect(func(errDisconnect error) {
		log.Print("Disconnected ", errDisconnect)
	})

	if errConnect := client.Connect(); errConnect != nil {
		log.Print(errConnect)

		return
	}

	<-client.SessionDone()
}
