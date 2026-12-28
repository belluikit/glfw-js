//go:build wasm

package glfw

import "syscall/js"

// Windows on <canvas> elements of a page, any number of them (CreateWindowOn).
//
// A window made by CreateWindow owns the page: it fills the viewport, listens
// on the whole document and cancels what it hears. One made here is a guest.
// It takes its element's size, hears only what is meant for it, and leaves the
// page's own fields, keys, wheel and focus order alone.

// page is what the windows on a page's canvases share. The browser has one
// focus and one pointer, whatever number of canvases there is.
var page struct {
	listening bool
	windows   []*Window

	active  *Window // has the keyboard
	over    *Window // was under the pointer at its last move
	pressed *Window // has the pointer since a button went down on it
	tab     int     // see TabDirection

	standIn func(el js.Value) bool
}

// guest is what a Window made by CreateWindowOn has besides the others.
type guest struct {
	extras   []js.Value // more elements that show the window, see AddElement
	removers []func()   // take its listeners off

	tabLeaves func(back bool) bool
	usesWheel func(xpos, ypos, xoff, yoff float64) bool
	outside   func()

	shouldClose bool
	hidden      bool // the page didn't show the canvas when it was last looked at
}

// CreateWindowOn makes a window that draws on canvas, an element the page
// already has. The canvas becomes a stop in the page's Tab order.
//
// The size callback tells that the element's size is no longer the canvas's, and
// that the page shows it again after hiding it.
// The canvas keeps its old one, and what it shows, until FitCanvas: giving a
// canvas a size empties it, so call that right before drawing.
//
// SwapBuffers doesn't wait for such a window. Draw them all, then call
// WaitFrame once.
func CreateWindowOn(canvas js.Value) (*Window, error) {
	w := &Window{canvas: canvas, guest: &guest{}}
	if api, ok := hints[ClientAPI]; !ok || api != NoAPI {
		context, err := newContext(canvas, hintedAttributes())
		if context.Equal(js.Value{}) {
			return nil, err
		}
		w.context = context
	}
	w.FitCanvas()
	canvas.Set("tabIndex", 0)
	canvas.Get("style").Set("outline", "none") // the toolkit shows its own focus

	listenToPage()
	page.windows = append(page.windows, w)
	w.listenOn(canvas)

	resized := js.FuncOf(func(js.Value, []js.Value) any {
		w.checkSize()
		return nil
	})
	observer := js.Global().Get("ResizeObserver").New(resized)
	observer.Call("observe", canvas)
	w.guest.removers = append(w.guest.removers, func() {
		observer.Call("disconnect")
		resized.Release()
	})
	return w, nil
}

// SetInputStandIn tells which elements stand in for a canvas while it has the
// keyboard: the hidden inputs a toolkit types through. Focusing one leaves the
// keyboard with the window that has it.
func SetInputStandIn(is func(el js.Value) bool) {
	page.standIn = is
}

// ActiveWindow is the window made by CreateWindowOn that has the keyboard, or
// nil when an element of the page's own has it, or none.
func ActiveWindow() *Window {
	return page.active
}

// TabDirection is 1 while Tab moves the focus, -1 while Shift+Tab does, and 0
// when something else does. Ask it inside a focus callback: it tells which end
// of the window the keyboard came in at.
func TabDirection() int {
	return page.tab
}

// SetTabCallback sets what decides, when Tab or Shift+Tab (back) is pressed,
// whether the focus leaves the window for the page. It is called inside the
// browser's key event and must not wait: the browser moves its focus as soon
// as the event is over.
func (w *Window) SetTabCallback(leaves func(back bool) bool) {
	if w.guest != nil {
		w.guest.tabLeaves = leaves
	}
}

// SetWheelCallback sets what decides whether the window uses a turn of the
// wheel at a point. One it doesn't use scrolls the page and never gets to the
// scroll callback. It is called inside the browser's event and must not wait.
// Without it the window uses every turn.
func (w *Window) SetWheelCallback(uses func(xpos, ypos, xoff, yoff float64) bool) {
	if w.guest != nil {
		w.guest.usesWheel = uses
	}
}

// SetOutsideCallback sets what is told of a press on the page outside
// everything the window shows, and of the page scrolling or changing size,
// while the window has more elements than its canvas (AddElement).
func (w *Window) SetOutsideCallback(f func()) {
	if w.guest != nil {
		w.guest.outside = f
	}
}

// AddElement makes el show a part of the window too, such as a menu that is
// larger than the canvas. Input on it is the window's, at positions relative to
// the canvas. remove ends that. It leaves the element on the page.
func (w *Window) AddElement(el js.Value) (remove func()) {
	if w.guest == nil {
		return func() {}
	}
	w.guest.extras = append(w.guest.extras, el)
	stop := w.listenOn(el)
	return func() {
		stop()
		for i, x := range w.guest.extras {
			if x.Equal(el) {
				w.guest.extras = append(w.guest.extras[:i:i], w.guest.extras[i+1:]...)
				return
			}
		}
	}
}

// FitCanvas gives the canvas the size its element has on the page now, in
// pixels of the screen, and reports whether that changed it. A canvas the page
// doesn't show keeps the size it had.
func (w *Window) FitCanvas() bool {
	if !w.outOfSize() {
		return false
	}
	width, height := w.GetSize()
	w.canvas.Set("width", width)
	w.canvas.Set("height", height)
	return true
}

func (w *Window) outOfSize() bool {
	w.devicePixelRatio = js.Global().Get("devicePixelRatio").Float()
	width, height := w.GetSize()
	oldWidth, oldHeight := w.GetFramebufferSize()
	return width > 0 && height > 0 && (width != oldWidth || height != oldHeight)
}

// checkSize calls the size callback when the canvas has to take a new size, and
// when the page shows the canvas again after not showing it.
func (w *Window) checkSize() {
	width, height := w.GetSize()
	hidden := width == 0 || height == 0
	shownAgain := w.guest.hidden && !hidden
	w.guest.hidden = hidden
	if (shownAgain || w.outOfSize()) && w.sizeCallback != nil {
		go w.sizeCallback(w, width, height)
	}
}

// WaitFrame waits for the browser's next animation frame, once for all the
// windows made by CreateWindowOn that were drawn since the last one.
func WaitFrame() {
	if !framePending {
		framePending = true
		js.Global().Call("requestAnimationFrame", animationFrameCallback)
	}
	<-animationFrameChan
	// Ask for the next one now, so that drawing late in this frame doesn't
	// cost the one after it.
	framePending = true
	js.Global().Call("requestAnimationFrame", animationFrameCallback)
}

// framePending is whether an animation frame was asked for, by any window, and
// has not been waited for.
var framePending bool

// listen calls f for the events of that name on target, until the function it
// returns is called.
func listen(target js.Value, name string, f func(ev js.Value), options ...any) (stop func()) {
	fn := js.FuncOf(func(_ js.Value, args []js.Value) any {
		f(args[0])
		return nil
	})
	target.Call("addEventListener", append([]any{name, fn}, options...)...)
	return func() {
		target.Call("removeEventListener", append([]any{name, fn}, options...)...)
		fn.Release()
	}
}

// listenToPage installs the listeners all windows on the page share. They stay
// for good: a page may take a window at any time.
func listenToPage() {
	if page.listening {
		return
	}
	page.listening = true

	listen(document, "focusin", func(ev js.Value) {
		el := targetOf(ev)
		if page.standIn != nil && page.standIn(el) {
			return
		}
		activate(windowOf(el, false))
	})
	listen(document, "focusout", func(ev js.Value) {
		if !ev.Get("relatedTarget").Truthy() { // or focusin follows
			activate(nil)
		}
	})
	listen(document, "keydown", pageKeyDown)
	listen(document, "keyup", func(ke js.Value) {
		w := page.active
		if w == nil || ke.Get("keyCode").IsUndefined() {
			return
		}
		key, mods := toKey(ke), toModifierKey(ke)
		w.noteKey(key, Release, mods)
		if w.keyCallback != nil {
			go w.keyCallback(w, key, -1, Release, mods)
		}
		ke.Call("preventDefault")
	})

	listen(document, "mousemove", pageMouseMove)
	// A drag that began on a window ends there, wherever the pointer is.
	listen(document, "mouseup", func(me js.Value) {
		if w := page.pressed; w != nil {
			if me.Get("buttons").Int() == 0 {
				page.pressed = nil
			}
			w.mouseButtonEvent(me, Release)
		}
	})

	// Capturing, as the page may stop an event on its way.
	listen(document, "mousedown", func(me js.Value) {
		tellOutside(windowOf(targetOf(me), true))
	}, true)
	listen(js.Global(), "scroll", func(js.Value) { tellOutside(nil) }, true)
	listen(js.Global(), "resize", func(js.Value) {
		tellOutside(nil)
		for _, w := range page.windows {
			w.checkSize() // the pixel ratio changes with no change of element size
		}
	})
}

// activate gives the keyboard to w, or with nil back to the page.
func activate(w *Window) {
	old := page.active
	if old == w {
		return
	}
	page.active = w
	// The new one hears first, so that going from one window to another never
	// looks like leaving them all.
	if w != nil && w.focusCallback != nil {
		w.focusCallback(w, true)
	}
	if old != nil && old.focusCallback != nil {
		old.focusCallback(old, false)
	}
}

// windowOf returns the window el is the canvas of, or, with extras, any
// element of. It returns nil for the page's own.
func windowOf(el js.Value, extras bool) *Window {
	for _, w := range page.windows {
		if w.canvas.Equal(el) {
			return w
		}
		if !extras {
			continue
		}
		for _, x := range w.guest.extras {
			if x.Equal(el) {
				return w
			}
		}
	}
	return nil
}

// targetOf is the element ev happened on, also one inside a web component, for
// which the event's own target names the component.
func targetOf(ev js.Value) js.Value {
	if path := ev.Call("composedPath"); path.Length() > 0 {
		return path.Index(0)
	}
	return ev.Get("target")
}

// tellOutside tells every window with more elements than its canvas, except
// the one given, that the page around it was used.
func tellOutside(except *Window) {
	for _, w := range page.windows {
		if w != except && len(w.guest.extras) > 0 && w.guest.outside != nil {
			w.guest.outside()
		}
	}
}

var forgetTab = js.FuncOf(func(js.Value, []js.Value) any {
	page.tab = 0
	return nil
})

func pageKeyDown(ke js.Value) {
	if ke.Get("keyCode").IsUndefined() {
		return // a browser filling in a field sends events that are no key's
	}
	key, mods := toKey(ke), toModifierKey(ke)

	// Noted in the page's own fields too: Tab may lead from one to a window.
	page.tab = 0
	if key == KeyTab && mods&^ModShift == 0 {
		page.tab = 1
		if mods&ModShift != 0 {
			page.tab = -1
		}
		// The browser moves the focus before it runs anything else. What moves
		// it after that is not this key.
		js.Global().Call("setTimeout", forgetTab, 0)
	}

	w := page.active
	if w == nil {
		return
	}
	if page.tab != 0 && w.guest.tabLeaves != nil && w.guest.tabLeaves(page.tab < 0) {
		// The browser goes on from what has the focus. That must be the canvas,
		// not an input standing in for it somewhere else on the page.
		w.canvas.Call("focus", map[string]any{"preventScroll": true})
		return
	}

	action := Press
	if ke.Get("repeat").Truthy() {
		action = Repeat
	}
	w.noteKey(key, action, mods)
	if w.keyCallback != nil {
		go w.keyCallback(w, key, -1, action, mods)
	}
	if char, ok := typedRune(ke, mods); ok && w.charCallback != nil {
		go w.charCallback(w, char)
	}
	ke.Call("preventDefault")
}

func pageMouseMove(me js.Value) {
	under := windowOf(targetOf(me), true)
	w := under
	if page.pressed != nil {
		w = page.pressed
	}
	if page.over != nil && page.over != w {
		page.over.pointerAt(-1, -1, me) // ends its hover
	}
	page.over = w
	if w != nil {
		x, y := w.position(me)
		w.pointerAt(x, y, me)
	}
}

// listenOn hears the presses and the wheel on el, which shows w.
func (w *Window) listenOn(el js.Value) (stop func()) {
	stops := []func(){
		listen(el, "mousedown", func(me js.Value) {
			page.pressed = w
			if page.active != w {
				w.canvas.Call("focus", map[string]any{"preventScroll": true})
			}
			w.mouseButtonEvent(me, Press)
		}),
		listen(el, "contextmenu", func(me js.Value) { me.Call("preventDefault") }),
		listen(el, "wheel", w.wheelEvent, map[string]any{"passive": false}),
	}
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		for _, f := range stops {
			f()
		}
	}
	w.guest.removers = append(w.guest.removers, stop)
	return stop
}

func (w *Window) wheelEvent(we js.Value) {
	if !we.Get("cancelable").Bool() {
		return // the browser is scrolling the page already
	}
	x, y := w.position(we)
	xoff, yoff := -we.Get("deltaX").Float(), -we.Get("deltaY").Float()
	if w.guest.usesWheel != nil && !w.guest.usesWheel(x, y, xoff, yoff) {
		return
	}
	we.Call("preventDefault")
	w.currentMods = toModifierKey(we)
	if w.scrollCallback == nil {
		return
	}
	// The page may have moved under a pointer that didn't.
	w.cursorPos = [2]float64{x, y}
	go func() {
		if w.cursorPosCallback != nil {
			w.cursorPosCallback(w, x, y)
		}
		w.scrollCallback(w, xoff, yoff)
	}()
}

func (w *Window) mouseButtonEvent(me js.Value, action Action) {
	button := me.Get("button").Int()
	if button < 0 || button > 2 {
		return
	}
	w.mouseButton[button] = action
	w.currentMods = toModifierKey(me)
	if w.mouseButtonCallback != nil {
		go w.mouseButtonCallback(w, MouseButton(button), action, w.currentMods)
	}
	me.Call("preventDefault")
}

// position is where ev happened from the canvas's corner, in screen pixels.
func (w *Window) position(ev js.Value) (x, y float64) {
	r := w.canvas.Call("getBoundingClientRect")
	return (ev.Get("clientX").Float() - r.Get("left").Float()) * w.devicePixelRatio,
		(ev.Get("clientY").Float() - r.Get("top").Float()) * w.devicePixelRatio
}

func (w *Window) pointerAt(x, y float64, me js.Value) {
	w.cursorPos = [2]float64{x, y}
	w.currentMods = toModifierKey(me)
	if w.cursorPosCallback != nil {
		go w.cursorPosCallback(w, x, y)
	}
}

// destroyGuest gives the canvas back to the page, which keeps the element.
func (w *Window) destroyGuest() {
	if page.active == w {
		activate(nil)
	}
	if page.over == w {
		page.over = nil
	}
	if page.pressed == w {
		page.pressed = nil
	}
	for i, x := range page.windows {
		if x == w {
			page.windows = append(page.windows[:i:i], page.windows[i+1:]...)
			break
		}
	}
	for _, remove := range w.guest.removers {
		remove()
	}
	w.guest.removers, w.guest.extras = nil, nil
}

// hintedAttributes is what the window hints ask of a WebGL context.
func hintedAttributes() *contextAttributes {
	attrs := defaultAttributes()
	attrs.Alpha = (hints[AlphaBits] > 0)
	if _, ok := hints[DepthBits]; ok {
		attrs.Depth = (hints[DepthBits] > 0)
	}
	attrs.Stencil = (hints[StencilBits] > 0)
	attrs.Antialias = (hints[Samples] > 0)
	attrs.PremultipliedAlpha = (hints[PremultipliedAlpha] > 0)
	attrs.PreserveDrawingBuffer = (hints[PreserveDrawingBuffer] > 0)
	attrs.PreferLowPowerToHighPerformance = (hints[PreferLowPowerToHighPerformance] > 0)
	attrs.FailIfMajorPerformanceCaveat = (hints[FailIfMajorPerformanceCaveat] > 0)
	return attrs
}

// noteKey keeps the state GetKey and GetCurrentMods answer from.
func (w *Window) noteKey(key Key, action Action, mods ModifierKey) {
	// Extend slice if needed.
	if needed := int(key) + 1; needed > len(w.keys) {
		w.keys = append(w.keys, make([]Action, needed-len(w.keys))...)
	}
	w.keys[key] = action
	w.currentMods = mods
}

// typedRune is the character a key press enters, if it enters one.
//
// An IME-processing key (keyCode 229 per MDN, or isComposing) must not
// synthesize a character: the composed text arrives through the DOM
// composition events on the host page's hidden input. The very first
// key of a composition reports isComposing=false (compositionstart has
// not fired yet) but already carries keyCode 229 — synthesizing from it
// leaked the first letter of every composition into the app (fyne#674).
func typedRune(ke js.Value, mods ModifierKey) (rune, bool) {
	if mods >= 2 || ke.Get("keyCode").Int() == 229 || ke.Get("isComposing").Truthy() {
		return 0, false
	}
	key := []rune(ke.Get("key").String())
	if len(key) != 1 {
		return 0, false
	}
	return key[0], true
}
