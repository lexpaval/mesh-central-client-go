package fakeagent

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"maps"
	"net/http"
	"slices"
	"sync"

	"github.com/gorilla/websocket"
)

// DesktopAgent serves the device side of a relay tunnel as an agent's KVM
// channel (protocol 2): it joins with "c", sends the screen size and, once
// the viewer set the compression, the screen as JPEG tiles, big ones as
// jumbo commands split over two messages. A left click paints a dot there
// and sends that tile, so input round-trips. It scales the screen down as
// the compression asks, as Windows agents do.
type DesktopAgent struct {
	// Screens by display ID, the lowest is shown first. Clicks paint on
	// them.
	Screens map[int]*image.RGBA
	// Positions, when set, place the screens on one virtual desktop, as
	// Windows does: the agent offers it as the display AllDisplays and
	// reports the layout, the screens' origins being their positions.
	Positions map[int]image.Point
	// Input, when set, gets every binary command the viewer sends, and the
	// options it sends before the protocol.
	Input func(cmd []byte)
	// Control, when set, gets the text messages the viewer sends once the
	// session started, such as autolock.
	Control func(msg []byte)
	// Consent messages are sent as the agent's console messages first. With
	// none, options asking the local user get the agent's message for that,
	// and the user allows access.
	Consent []string

	mu sync.Mutex
}

// DemoScreen draws a w*h desktop with a window on it.
func DemoScreen(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(30 + 40*y/h), uint8(60 + 60*y/h), uint8(110 + 80*x/w), 255})
		}
	}
	win := image.Rect(w/8, h/8, w*5/8, h*5/8)
	draw.Draw(img, win, image.NewUniform(color.RGBA{236, 236, 236, 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(win.Min.X, win.Min.Y, win.Max.X, win.Min.Y+h/20), image.NewUniform(color.RGBA{60, 64, 72, 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(0, h-h/16, w, h), image.NewUniform(color.RGBA{24, 26, 30, 255}), image.Point{}, draw.Src)
	return img
}

func kvm(cmd int, payload ...byte) []byte {
	b := make([]byte, 4, 4+len(payload))
	binary.BigEndian.PutUint16(b, uint16(cmd))
	binary.BigEndian.PutUint16(b[2:], uint16(min(4+len(payload), 0xffff)))
	return append(b, payload...)
}

func (a *DesktopAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	up := websocket.Upgrader{}
	c, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer c.Close()
	c.WriteMessage(websocket.TextMessage, []byte("c"))
	msgs, err := options(c, "2", consentDesktop, a.Input)
	if err != nil {
		return
	}
	if msgs == nil {
		msgs = a.Consent
	}
	for i, msg := range msgs {
		c.WriteMessage(websocket.TextMessage, []byte(`{"ctrlChannel":"102938","type":"console","msg":"`+msg+`","msgid":`+string(rune('1'+i))+`}`))
	}
	if len(msgs) == 1 { // allowed: the agent takes its message back, as meshcore.js does
		c.WriteMessage(websocket.TextMessage, []byte(`{"ctrlChannel":"102938","type":"console","msg":null,"msgid":0}`))
	}

	screens := maps.Clone(a.Screens)
	var layout []byte
	if a.Positions != nil {
		var all image.Rectangle
		for id, s := range a.Screens {
			all = all.Union(s.Bounds().Add(a.Positions[id]))
		}
		img := image.NewRGBA(all.Sub(all.Min))
		for id, s := range a.Screens {
			p := a.Positions[id]
			draw.Draw(img, s.Bounds().Add(p.Sub(all.Min)), s, image.Point{}, draw.Src)
			layout = append(layout, byte(id>>8), byte(id), byte(p.X>>8), byte(p.X), byte(p.Y>>8), byte(p.Y),
				byte(s.Bounds().Dx()>>8), byte(s.Bounds().Dx()), byte(s.Bounds().Dy()>>8), byte(s.Bounds().Dy()))
		}
		screens[0xffff] = img
	}
	ids := slices.Sorted(maps.Keys(screens))
	display := ids[0]
	screen := func() *image.RGBA { return screens[display] }
	scaling := 1024
	// frame is the screen as sent, scaled to scaling/1024.
	frame := func() *image.RGBA {
		if scaling == 1024 {
			return screen()
		}
		src := screen()
		b := src.Bounds()
		img := image.NewRGBA(image.Rect(0, 0, b.Dx()*scaling/1024, b.Dy()*scaling/1024))
		for y := range img.Rect.Dy() {
			for x := range img.Rect.Dx() {
				img.SetRGBA(x, y, src.RGBAAt(x*1024/scaling, y*1024/scaling))
			}
		}
		return img
	}
	sendSize := func() {
		b := frame().Bounds()
		c.WriteMessage(websocket.BinaryMessage, kvm(7, byte(b.Dx()>>8), byte(b.Dx()), byte(b.Dy()>>8), byte(b.Dy())))
	}
	sendTile := func(r image.Rectangle, split bool) {
		var buf bytes.Buffer
		a.mu.Lock()
		jpeg.Encode(&buf, frame().SubImage(r), &jpeg.Options{Quality: 90})
		a.mu.Unlock()
		tile := kvm(3, append([]byte{byte(r.Min.X >> 8), byte(r.Min.X), byte(r.Min.Y >> 8), byte(r.Min.Y)}, buf.Bytes()...)...)
		if len(tile) > 0xffff {
			jumbo := kvm(27, 0, 0, 0, 0)
			binary.BigEndian.PutUint32(jumbo[4:], uint32(len(tile)))
			tile = append(jumbo, tile...)
		}
		if split {
			c.WriteMessage(websocket.BinaryMessage, tile[:len(tile)/2])
			tile = tile[len(tile)/2:]
		}
		c.WriteMessage(websocket.BinaryMessage, tile)
	}
	sendScreen := func() {
		b := frame().Bounds()
		for y := 0; y < b.Dy(); y += 256 {
			sendTile(image.Rect(0, y, b.Dx(), min(y+256, b.Dy())), y == 0)
		}
	}

	sendSize()
	for {
		mt, m, err := c.ReadMessage()
		if err != nil {
			return
		}
		if mt == websocket.TextMessage && a.Control != nil {
			a.Control(m)
		}
		if mt != websocket.BinaryMessage || len(m) < 4 {
			continue
		}
		if a.Input != nil {
			a.Input(m)
		}
		switch binary.BigEndian.Uint16(m) {
		case 5, 6: // compression, refresh
			if len(m) >= 8 && m[1] == 5 {
				if s := int(binary.BigEndian.Uint16(m[6:])); s != scaling && s >= 64 && s <= 1024 {
					scaling = s
					sendSize()
				}
			}
			sendScreen()
		case 2: // mouse
			if len(m) == 10 && m[5] == 0x02 {
				x, y := int(binary.BigEndian.Uint16(m[6:]))*1024/scaling, int(binary.BigEndian.Uint16(m[8:]))*1024/scaling
				dot := image.Rect(x-4, y-4, x+5, y+5).Intersect(screen().Bounds())
				a.mu.Lock()
				draw.Draw(screen(), dot, image.NewUniform(color.RGBA{229, 83, 75, 255}), image.Point{}, draw.Src)
				a.mu.Unlock()
				switch {
				case dot.Empty():
				case scaling == 1024:
					sendTile(dot, false)
				default:
					sendScreen()
				}
			}
		case 11: // get displays
			if layout != nil {
				c.WriteMessage(websocket.BinaryMessage, kvm(82, layout...))
			}
			p := []byte{byte(len(ids) >> 8), byte(len(ids))}
			for _, id := range append(slices.Clone(ids), display) {
				p = append(p, byte(id>>8), byte(id))
			}
			c.WriteMessage(websocket.BinaryMessage, kvm(11, p...))
		case 12: // set display
			if len(m) == 6 {
				if id := int(binary.BigEndian.Uint16(m[4:])); screens[id] != nil {
					display = id
					sendSize()
					sendScreen()
				}
			}
		}
	}
}
