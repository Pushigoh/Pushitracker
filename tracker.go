package main

import (
	"image"
	"image/color"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"golang.org/x/image/font"
)

// Layout sizes in dp (scaled by the window's DPI).
const (
	margin      = 8
	barHeight   = 26
	barButton   = 24
	barGap      = 6
	itemIndent  = 65 // where the item display starts, until it is dragged
	panelWidth  = 240
	panelPad    = 10
	fieldH      = 28
	sliderH     = 24
	rowH        = 24
	btnH        = 28
	tabH        = 28 // the settings panel's tab row
	sectionGap  = 12 // space above the panel's buttons, with a line in it
	fadeTime    = 300 * time.Millisecond
	caretBlink  = 530 * time.Millisecond
	minAlphaHit = 1 // nearly invisible, but keeps icon gaps clickable
)

var (
	colChrome      = withAlpha(rgb(0x2a2b30), 0xdd)
	colChromeGlyph = rgb(0xd6d7db)
	colPanel       = withAlpha(rgb(0x1e1f22), 0xf2)
	colPanelBorder = rgb(0x3a3b40)
	colField       = rgb(0x2a2b30)
	colTalk        = rgb(0x3ccf6e)
)

// meterInterval is how often the mic level redraws while it is shown, and
// meterH the level bar's height in dp.
const (
	meterInterval = 100 * time.Millisecond
	meterH        = 8
)

// levelFrac is how far along a level bar a level in dBFS is: the bar runs
// over the talk threshold's range.
func levelFrac(db float64) float64 {
	return math.Max(0, math.Min(1, (db-MinTalkThreshold)/(MaxTalkThreshold-MinTalkThreshold)))
}

type hitKind int

// Kinds from hitGear on are part of the chrome or the settings panel.
const (
	hitNone hitKind = iota
	hitIcon
	hitDrag
	hitGear
	hitPanel
	hitSizeField
	hitSlider
	hitOnTop
	hitSave
	hitReset
	hitChangeGame
	hitExit
	hitMic
	hitTab
)

type hit struct {
	r    image.Rectangle
	kind hitKind
	idx  int
}

// Surface is which window an input event or hit test is for: the tracker
// itself, or the settings panel, which has a window of its own so it can be
// dragged around.
type Surface int

const (
	SurfMain Surface = iota
	SurfPanel
)

// Action tells the window what to do after a mouse press.
type Action int

const (
	ActNone Action = iota
	ActDrag
	ActCapture
	ActFocus
	ActTopmost
	ActSave
	ActConfirmReset // ask first, then reset (see ResetLayout)
	ActClose
	ActExit // close, asking first if there are unsaved changes
	ActChooseMic
)

// Virtual-key codes the size fields understand.
const (
	vkBack   = 0x08
	vkReturn = 0x0D
	vkEscape = 0x1B
	vkUp     = 0x26
	vkDown   = 0x28
)

type iconState struct {
	def   IconDef
	stage int // -1 = not collected (grayscale first stage)
	// Each stage's image as loaded, and at the icon size in colour and in
	// grey. A gif plays from when the tracker opened.
	srcs   []*animSource
	colors []*SizedAnim
	grays  []*SizedAnim

	fadeFrom  float64
	fadeStart time.Time
}

// colorAmount is 0 for fully grayscale and 1 for full colour, easing between
// the two over fadeTime after each toggle.
func (s *iconState) colorAmount(now time.Time) (float64, bool) {
	target := 0.0
	if s.stage >= 0 {
		target = 1
	}
	t := float64(now.Sub(s.fadeStart)) / float64(fadeTime)
	if s.fadeStart.IsZero() || t >= 1 {
		return target, false
	}
	return s.fadeFrom + (target-s.fadeFrom)*t, true
}

// advance moves to the next stage: off → stage 1 → stage 2 … → off.
func (s *iconState) advance(now time.Time) {
	s.fadeFrom, _ = s.colorAmount(now)
	s.fadeStart = now
	if s.stage+1 < len(s.def.Stages) {
		s.stage++
	} else {
		s.stage = -1
	}
}

// clear turns the icon back to not collected, fading to grey.
func (s *iconState) clear(now time.Time) {
	if s.stage < 0 {
		return
	}
	s.fadeFrom, _ = s.colorAmount(now)
	s.fadeStart = now
	s.stage = -1
}

func (s *iconState) shownStage() int { return max(s.stage, 0) }

// The settings panel's tabs, in order, and what each tab says.
const (
	charSection    = "Character & item"
	iconSection    = "Icons"
	overlaySection = "Overlays"
	micSection     = "Microphone"
)

var (
	sectionOrder = []string{charSection, iconSection, overlaySection, micSection}
	tabLabels    = map[string]string{charSection: "Character", micSection: "Mic"}
)

// sizeControl is one "label [field] px" + slider block in the settings panel.
type sizeControl struct {
	section  string // the tab it is on
	label    string
	unit     string
	min, max int
	step     int // for arrow keys and the mouse wheel
	get      func() int
	set      func(int) // applies a new (already clamped) value
}

func (c *sizeControl) clamp(n int) int { return min(max(n, c.min), c.max) }

type Tracker struct {
	game     *Game
	charDir  string
	gameDir  string // the game's own images for the character ("" if none)
	settings *Settings
	gs       *GameSettings // this game's sizes, always-on-top and positions
	cache    *AnimCache

	scale    float64
	iconPx   int // icon size in pixels the icon images were built for
	icons    []*iconState
	iconKeys []string // each icon's name in the settings file: "<row>/<icon>"
	rowStart []int    // index into icons where each row starts

	// The overlays' images as loaded, by path, and each overlay's images at
	// its current size, built as they are shown. A gif overlay plays from
	// when the tracker opened. overlayIcon is the icon each is linked to (-1
	// for none).
	overlaySrc   map[string]*animSource
	overlaySized []map[overlayImage]*SizedAnim
	overlayIcon  []int
	overlayScale float64

	started time.Time // when the tracker opened; the game's idle image plays from here
	// The clicked item being shown (empty for the idle image), and the one
	// to show once the item delay is up (empty for none).
	itemPath   string
	itemStart  time.Time
	nextItem   string
	nextItemAt time.Time
	// The character image shown (idle, or a reward until resetAt) and when
	// it started; idle plays from started, so it keeps one cycle with talk.
	// charTalk is the reward image's talk version ("" for none).
	charPath  string
	charTalk  string
	charStart time.Time
	resetAt   time.Time

	// The character's talk image ("" if it has none), shown instead of idle
	// while the mic is over the threshold.
	talkPath string
	// Mic state. The capture thread sets talking and level (dBFS bits) and
	// reads the thresholds and hold, copies of the settings; gate and the
	// meter's last post are its own.
	talking   atomic.Bool
	micLevel  atomic.Uint64
	openDb    atomic.Int32
	closeDb   atomic.Int32
	hold      atomic.Int32
	gate      talkGate
	meterPost time.Time
	meterAt   int
	micOn     bool   // capturing
	micNote   string // a problem, shown after the mic's name

	// The settings panel as last drawn, and its level bar, so the bar alone
	// can be redrawn as the level changes; meterFill and meterTalk are what
	// it shows.
	panelImg  *image.RGBA
	meterBar  image.Rectangle
	meterFill int
	meterTalk bool

	panelOpen bool
	pressed   int      // icon index held down, -1 if none
	hits      [2][]hit // per Surface, from the last render
	face      font.Face
	faceScale float64

	controls []*sizeControl
	tab      string // the settings panel's tab on show
	// The item size before rounding, so it keeps its proportion to the
	// character however often the character is resized.
	itemExact float64
	tracks    []image.Rectangle // each control's slider track, from the last render

	// Size field being edited (-1 if none). fresh means the text is all
	// selected, so the next digit replaces it.
	editIdx    int
	editText   string
	editFresh  bool
	caretStart time.Time

	// Slider being dragged (-1 if none). slideTrack is where its track was
	// when the drag started, so the value follows the mouse even while the
	// window resizes underneath.
	slideIdx   int
	slideTrack image.Rectangle

	ChangeGame bool
}

func NewTracker(sel *Selection) *Tracker {
	t := &Tracker{
		game:     sel.Game,
		charDir:  sel.CharDir,
		settings: sel.Settings,
		gs:       sel.Settings.LoadGameSettings(sel.Game.Name),
		cache:    NewAnimCache(),
		scale:    1,
		pressed:  -1,
		editIdx:  -1,
		slideIdx: -1,
	}
	for _, r := range t.game.Rows {
		t.rowStart = append(t.rowStart, len(t.icons))
		for _, def := range r.Icons {
			t.icons = append(t.icons, &iconState{def: def, stage: -1})
			t.iconKeys = append(t.iconKeys, r.Name+"/"+def.Key)
		}
	}
	t.rowStart = append(t.rowStart, len(t.icons))
	for _, ov := range t.game.Overlays {
		t.overlayIcon = append(t.overlayIcon, slices.Index(t.iconKeys, ov.Icon))
	}

	t.controls = []*sizeControl{
		{
			section: iconSection, label: "Icon size", unit: "px", min: MinIconSize, max: MaxIconSize, step: 1,
			get: t.iconSize,
			set: func(n int) {
				t.gs.IconSize = n
				t.prepare()
			},
		},
		{
			section: iconSection, label: "Icon spacing", unit: "px", min: 0, max: MaxIconSpacing, step: 1,
			get: func() int { return t.gs.IconSpacing },
			set: func(n int) { t.gs.IconSpacing = n },
		},
		{
			section: iconSection, label: "Row spacing", unit: "px", min: 0, max: MaxRowSpacing, step: 1,
			get: func() int { return t.gs.RowSpacing },
			set: func(n int) { t.gs.RowSpacing = n },
		},
		{
			section: charSection, label: "Character size", unit: "px", min: MinCharSize, max: MaxCharSize, step: 10,
			get: t.charSize,
			set: func(n int) {
				// The item above the character's head grows and shrinks with it.
				t.itemExact *= float64(n) / float64(t.gs.CharSize)
				t.itemExact = math.Max(MinItemSize, math.Min(MaxItemSize, t.itemExact))
				t.gs.ItemSize = int(math.Round(t.itemExact))
				t.gs.CharSize = n
			},
		},
		{
			section: charSection, label: "Reward time", unit: "s", min: MinRewardSeconds, max: MaxRewardSeconds, step: 1,
			get: func() int { return t.gs.RewardSeconds },
			set: func(n int) { t.gs.RewardSeconds = n },
		},
		{
			section: charSection, label: "Item delay", unit: "ms", min: 0, max: MaxItemDelayMs, step: 100,
			get: func() int { return t.gs.ItemDelayMs },
			set: func(n int) { t.gs.ItemDelayMs = n },
		},
		{
			section: charSection, label: "Item size", unit: "px", min: MinItemSize, max: MaxItemSize, step: 5,
			get: func() int { return t.gs.ItemSize },
			set: func(n int) { t.gs.ItemSize, t.itemExact = n, float64(n) },
		},
		{
			section: micSection, label: "Open threshold", unit: "dB", min: MinTalkThreshold, max: MaxTalkThreshold, step: 1,
			get: func() int { return t.gs.TalkOpenDb },
			set: func(n int) {
				t.gs.TalkOpenDb = n
				t.openDb.Store(int32(n))
			},
		},
		{
			section: micSection, label: "Close threshold", unit: "dB", min: MinTalkThreshold, max: MaxTalkThreshold, step: 1,
			get: func() int { return t.gs.TalkCloseDb },
			set: func(n int) {
				t.gs.TalkCloseDb = n
				t.closeDb.Store(int32(n))
			},
		},
		{
			section: micSection, label: "Talk hold", unit: "ms", min: 0, max: MaxTalkHoldMs, step: 50,
			get: func() int { return t.gs.TalkHoldMs },
			set: func(n int) {
				t.gs.TalkHoldMs = n
				t.hold.Store(int32(n))
			},
		},
	}
	t.openDb.Store(int32(t.gs.TalkOpenDb))
	t.closeDb.Store(int32(t.gs.TalkCloseDb))
	t.hold.Store(int32(t.gs.TalkHoldMs))
	t.micLevel.Store(math.Float64bits(micSilence))
	for i, ov := range t.game.Overlays {
		t.controls = append(t.controls, &sizeControl{
			section: overlaySection, label: ov.Name, unit: "%", min: MinOverlaySize, max: MaxOverlaySize, step: 5,
			get: func() int { return t.overlaySize(i) },
			set: func(n int) {
				if n == 100 {
					delete(t.gs.OverlaySize, ov.Name)
				} else {
					if t.gs.OverlaySize == nil {
						t.gs.OverlaySize = map[string]int{}
					}
					t.gs.OverlaySize[ov.Name] = n
				}
				t.scaleOverlay(i)
			},
		})
	}
	// Grouped by tab, in tab order.
	slices.SortStableFunc(t.controls, func(a, b *sizeControl) int {
		return slices.Index(sectionOrder, a.section) - slices.Index(sectionOrder, b.section)
	})
	t.tab = t.tabs()[0]
	t.itemExact = float64(t.gs.ItemSize)
	t.tracks = make([]image.Rectangle, len(t.controls))

	t.started = time.Now()
	if sel.Character != "" {
		t.gameDir = gameCharDir(t.game.Dir, sel.Character)
	}
	t.charPath, t.charStart = t.charImage(idleName), t.started
	t.talkPath = t.charImage(talkName)
	return t
}

// charImage is the character image called name: the game's own, or else the
// character's.
func (t *Tracker) charImage(name string) string {
	if p := characterImage(t.gameDir, name); p != "" {
		return p
	}
	return characterImage(t.charDir, name)
}

// talkGate decides when the character is talking: from the moment the level
// reaches the open threshold until it has stayed under the close threshold
// for the hold time, so it doesn't flicker between words.
type talkGate struct {
	talking  bool
	lastLoud time.Time
}

// feed takes a level in dBFS; it reports whether talking changed. A close
// threshold above the open one counts as the open one.
func (g *talkGate) feed(db, open, close float64, hold time.Duration, now time.Time) bool {
	was := g.talking
	close = min(close, open)
	switch {
	case math.IsInf(db, -1): // the mic stopped
		g.talking = false
	case !g.talking && db >= open:
		g.talking, g.lastLoud = true, now
	case g.talking && db >= close:
		g.lastLoud = now
	case g.talking && now.Sub(g.lastLoud) >= hold:
		g.talking = false
	}
	return g.talking != was
}

// MicLevel takes the mic's level in dBFS (-Inf when it stops), from the
// capture thread. It reports whether the character started or stopped
// talking, and whether the level bar should be redrawn: at most every
// meterInterval, and only when the level has moved.
func (t *Tracker) MicLevel(db float64, now time.Time) (talk, meter bool) {
	t.micLevel.Store(math.Float64bits(max(db, micSilence)))
	hold := time.Duration(t.hold.Load()) * time.Millisecond
	if talk = t.gate.feed(db, float64(t.openDb.Load()), float64(t.closeDb.Load()), hold, now); talk {
		t.talking.Store(t.gate.talking)
	}
	if at := int(levelFrac(db) * 1000); at != t.meterAt && now.Sub(t.meterPost) >= meterInterval {
		t.meterAt, t.meterPost, meter = at, now, true
	}
	return talk, meter
}

// CanTalk reports whether the character has a talk image.
func (t *Tracker) CanTalk() bool { return t.talkPath != "" }

// SetMic records whether the mic is capturing, and if not, why (shown in the
// settings panel). Call it with the capture thread stopped.
func (t *Tracker) SetMic(on bool, note string) {
	t.micOn, t.micNote = on, note
	t.gate = talkGate{}
	t.talking.Store(false)
	t.micLevel.Store(math.Float64bits(micSilence))
}

// micLabel is the chosen mic's name and state, for the settings panel.
func (t *Tracker) micLabel() string {
	name := t.settings.MicName
	if t.settings.MicID == "" {
		return "None"
	}
	if name == "" {
		name = "Microphone"
	}
	if t.micNote != "" {
		name += " (" + t.micNote + ")"
	}
	return name
}

func (t *Tracker) gifFile(id string) string { return filepath.Join(t.game.GifsDir, id+".gif") }

func (t *Tracker) px(dp float64) int { return int(math.Round(dp * t.scale)) }

func (t *Tracker) iconSize() int { return t.gs.IconSize }
func (t *Tracker) charSize() int { return t.gs.CharSize }

// Game returns this game's settings, which the window keeps positions in.
func (t *Tracker) Game() *GameSettings { return t.gs }

// SaveGame writes this game's settings file. The window calls it for the
// panel's Save button, after recording where everything is.
func (t *Tracker) SaveGame() {
	t.settings.stamp(t.gs)
	_ = t.gs.Save()
}

// closePanel closes the settings panel. Changes stay for this session but
// are only written to disk by Save.
func (t *Tracker) closePanel() {
	if t.editIdx >= 0 {
		t.commitEdit()
	}
	t.panelOpen = false
}

// ResetLayout puts the icon, character, item and overlay sizes and the icon
// spacing back to their defaults, and the icons back in their rows. The
// window then moves the character, item and overlays back to where they
// start. Like any change, it is kept on Save.
func (t *Tracker) ResetLayout() {
	t.editIdx = -1
	t.gs.IconSize, t.gs.CharSize, t.gs.ItemSize = DefaultIconSize, DefaultCharSize, DefaultItemSize
	t.gs.IconSpacing, t.gs.RowSpacing = DefaultIconSpacing, 0
	t.gs.IconPos = nil
	t.gs.OverlayPos = nil
	t.gs.OverlaySize = nil
	t.itemExact = DefaultItemSize
	t.overlayScale = 0 // rescale the overlays
	t.prepare()
}

// SetScale is called with the window's DPI scale (1 = 96 DPI).
func (t *Tracker) SetScale(s float64) {
	if s <= 0 {
		s = 1
	}
	t.scale = s
	t.prepare()
}

// prepare (re)builds everything that depends on pixel sizes.
func (t *Tracker) prepare() {
	if size := t.px(float64(t.iconSize())); size != t.iconPx {
		t.iconPx = size
		for _, s := range t.icons {
			s.colors, s.grays = nil, nil
			for k, st := range s.def.Stages {
				if len(s.srcs) <= k {
					src := loadSource(st.Path)
					if src == nil {
						src = blankSource()
					}
					s.srcs = append(s.srcs, src)
				}
				// Frames are scaled as they are shown, straight from the
				// full-size image: the slider passes through many sizes.
				s.colors = append(s.colors, newSized(st.Path, s.srcs[k], size, size))
				g := newSized(st.Path, s.srcs[k], size, size)
				g.gray = true
				s.grays = append(s.grays, g)
			}
		}
	}
	if t.faceScale != t.scale {
		t.face, t.faceScale = newFace(13*t.scale), t.scale
	}
	if t.overlaySrc == nil {
		t.overlaySrc = map[string]*animSource{}
		t.overlaySized = make([]map[overlayImage]*SizedAnim, len(t.game.Overlays))
	}
	if t.overlayScale != t.scale {
		t.overlayScale = t.scale
		for i := range t.overlaySized {
			t.scaleOverlay(i)
		}
	}
}

// overlayImage is one of an overlay's images, in colour or in grey.
type overlayImage struct {
	path string
	gray bool
}

// overlaySize is overlay i's size setting, in percent of its own size.
func (t *Tracker) overlaySize(i int) int {
	if n, ok := t.gs.OverlaySize[t.game.Overlays[i].Name]; ok {
		return n
	}
	return 100
}

// scaleOverlay has overlay i's images rebuilt at its size setting and the
// display scale.
func (t *Tracker) scaleOverlay(i int) {
	t.overlaySized[i] = map[overlayImage]*SizedAnim{}
}

// overlayAnim is one of overlay i's images at its current size, or nil if
// it can't be loaded.
func (t *Tracker) overlayAnim(i int, img overlayImage) *SizedAnim {
	if a, ok := t.overlaySized[i][img]; ok {
		return a
	}
	src, ok := t.overlaySrc[img.path]
	if !ok {
		src = loadSource(img.path)
		t.overlaySrc[img.path] = src
	}
	var a *SizedAnim
	if src != nil && !src.bounds.Empty() {
		k := t.scale * float64(t.overlaySize(i)) / 100
		w := max(int(math.Round(float64(src.bounds.Dx())*k)), 1)
		h := max(int(math.Round(float64(src.bounds.Dy())*k)), 1)
		a = newSized(img.path, src, w, h)
		a.gray = img.gray
	}
	t.overlaySized[i][img] = a
	return a
}

// overlayShown is the image overlay i shows now (path "" for none). A linked
// one shows its icon's stage, or while the icon isn't collected, its off
// image, or else the first stage's in grey.
func (t *Tracker) overlayShown(i int) overlayImage {
	ov := &t.game.Overlays[i]
	if t.overlayIcon[i] < 0 {
		return overlayImage{path: ov.Path}
	}
	switch s := t.icons[t.overlayIcon[i]]; {
	case s.stage >= 0:
		return overlayImage{path: ov.Stages[s.stage]}
	case ov.Off != "":
		return overlayImage{path: ov.Off}
	}
	return overlayImage{path: ov.Stages[0], gray: true}
}

// NumOverlays is how many overlays the game has.
func (t *Tracker) NumOverlays() int { return len(t.game.Overlays) }

// RenderOverlays returns each overlay's picture now, and when one next
// changes (zero if none is animated). The pictures may be cached frames, so
// they must not be changed.
func (t *Tracker) RenderOverlays(now time.Time) ([]*image.RGBA, time.Time) {
	imgs := make([]*image.RGBA, len(t.game.Overlays))
	var next time.Time
	for i := range imgs {
		var a *SizedAnim
		if img := t.overlayShown(i); img.path != "" {
			a = t.overlayAnim(i, img)
		}
		if a == nil {
			imgs[i] = image.NewRGBA(image.Rectangle{})
			continue
		}
		var d time.Duration
		imgs[i], d = a.Frame(now.Sub(t.started))
		if at := now.Add(d); d > 0 && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	return imgs, next
}

// OverlayOffsets are where the overlays start relative to the tracker's
// top-left corner, until they are dragged: one under another, starting where
// the icons do, each taking the height of its first image.
func (t *Tracker) OverlayOffsets() []image.Point {
	offs := make([]image.Point, len(t.game.Overlays))
	y := t.px(margin) + t.px(barHeight) + t.px(barGap)
	for i, ov := range t.game.Overlays {
		offs[i] = image.Pt(t.px(margin), y)
		if a := t.overlayAnim(i, overlayImage{path: ov.Images()[0]}); a != nil {
			y += a.h
		}
	}
	return offs
}

// OverlayName is what overlay i's position is saved under.
func (t *Tracker) OverlayName(i int) string { return t.game.Overlays[i].Name }

// setControl applies a value to control i; it reports whether it changed.
func (t *Tracker) setControl(i, n int) bool {
	c := t.controls[i]
	n = c.clamp(n)
	changed := n != c.get()
	if changed {
		c.set(n)
	}
	return changed
}

// trackerLayout is where everything in the tracker is. The bar and the icons'
// rows fill (0,0)-size; icons that have been dragged out of their place can
// be anywhere, even left of or above that, and bounds covers them too.
type trackerLayout struct {
	size       image.Point
	bounds     image.Rectangle
	grip, gear image.Rectangle
	icons      []image.Rectangle
	iconsEnd   int // y just below the last icon row
}

func (t *Tracker) layout() trackerLayout {
	var l trackerLayout
	m, gap, icon := t.px(margin), t.px(float64(t.gs.IconSpacing)), t.iconPx

	contentW := t.px(panelWidth)
	y := m + t.px(barHeight) + t.px(barGap)
	l.icons = make([]image.Rectangle, len(t.icons))
	rowGap, first := t.px(float64(t.gs.RowSpacing)), true
	for r := 0; r+1 < len(t.rowStart); r++ {
		from, to := t.rowStart[r], t.rowStart[r+1]
		if from == to {
			continue // empty rows take no space
		}
		if !first {
			y += rowGap
		}
		first = false
		x := m
		for i := from; i < to; i++ {
			l.icons[i] = image.Rect(x, y, x+icon, y+icon).Add(t.iconShift(i))
			x += icon + gap
		}
		contentW = max(contentW, x-gap-m)
		y += icon
	}
	l.iconsEnd = y
	l.size = image.Pt(contentW+2*m, y+m)

	b := t.px(barButton)
	top := m + (t.px(barHeight)-b)/2
	l.gear = image.Rect(l.size.X-m-b, top, l.size.X-m, top+b)
	l.grip = l.gear.Sub(image.Pt(b+t.px(4), 0))

	l.bounds = image.Rectangle{Max: l.size}
	for _, r := range l.icons {
		l.bounds = l.bounds.Union(r)
	}
	return l
}

// iconShift is how far icon i has been dragged from its place in its row, in
// pixels. It is kept in icon sizes, so the icons keep their arrangement when
// they are resized.
func (t *Tracker) iconShift(i int) image.Point {
	off, ok := t.gs.IconPos[t.iconKeys[i]]
	if !ok {
		return image.Point{}
	}
	return image.Pt(int(math.Round(off[0]*float64(t.iconPx))), int(math.Round(off[1]*float64(t.iconPx))))
}

// IconAt returns the icon at p (in the tracker's coordinates), or -1.
func (t *Tracker) IconAt(p image.Point) int {
	if h := t.hitAt(SurfMain, p); h.kind == hitIcon {
		return h.idx
	}
	return -1
}

// RowOf returns the icons in the same row as icon i.
func (t *Tracker) RowOf(i int) []int {
	for r := 0; r+1 < len(t.rowStart); r++ {
		if from, to := t.rowStart[r], t.rowStart[r+1]; i >= from && i < to {
			row := make([]int, 0, to-from)
			for j := from; j < to; j++ {
				row = append(row, j)
			}
			return row
		}
	}
	return []int{i}
}

// IconPositions and SetIconPositions get and put back where every icon has
// been dragged to, for undo.
func (t *Tracker) IconPositions() map[string][2]float64 { return maps.Clone(t.gs.IconPos) }

func (t *Tracker) SetIconPositions(p map[string][2]float64) { t.gs.IconPos = maps.Clone(p) }

// IconOffset is how far icon i has been dragged from its place in its row,
// in icon sizes.
func (t *Tracker) IconOffset(i int) [2]float64 { return t.gs.IconPos[t.iconKeys[i]] }

// MoveIcon puts icon i at offset (in icon sizes) from its place in its row,
// moved by d pixels. Like any change, it is kept on Save.
func (t *Tracker) MoveIcon(i int, from [2]float64, d image.Point) {
	k := float64(max(t.iconPx, 1))
	round := func(v float64) float64 { return math.Round(v*1000) / 1000 }
	off := [2]float64{round(from[0] + float64(d.X)/k), round(from[1] + float64(d.Y)/k)}
	if t.gs.IconPos == nil {
		t.gs.IconPos = map[string][2]float64{}
	}
	if off == [2]float64{} {
		delete(t.gs.IconPos, t.iconKeys[i])
	} else {
		t.gs.IconPos[t.iconKeys[i]] = off
	}
}

func (t *Tracker) Size() image.Point { return t.layout().size }

// PanelSize is the settings panel window's size in pixels. It is as tall as
// the tallest tab, so it keeps its size and its buttons stay put whichever
// tab is shown.
func (t *Tracker) PanelSize() image.Point {
	content := 0
	for _, tab := range t.tabs() {
		content = max(content, t.tabHeight(tab))
	}
	h := t.panelTop() + content + t.px(sectionGap) +
		t.px(rowH) + 3*(t.px(12)+t.px(btnH)) + t.px(panelPad)
	return image.Pt(t.px(panelWidth), h)
}

// panelTop is where the tab's settings start: under the tab row.
func (t *Tracker) panelTop() int { return t.px(panelPad) + t.px(tabH) + t.px(12) }

// tabs are the settings panel's tabs, in order: the sections that have
// settings in them.
func (t *Tracker) tabs() []string {
	var tabs []string
	for _, c := range t.controls {
		if !slices.Contains(tabs, c.section) {
			tabs = append(tabs, c.section)
		}
	}
	return tabs
}

// tabHeight is the height of a tab's settings.
func (t *Tracker) tabHeight(tab string) int {
	block := t.px(fieldH) + t.px(6) + t.px(sliderH) + t.px(12)
	h := 0
	for _, c := range t.controls {
		if c.section == tab {
			h += block
		}
	}
	if tab == micSection {
		h += t.micRowH()
	}
	return h
}

// micRowH is the height of the mic's name, level bar and Choose microphone
// button, at the top of the Microphone section.
func (t *Tracker) micRowH() int {
	return t.px(rowH) + t.px(2) + t.px(meterH) + t.px(10) + t.px(btnH) + t.px(12)
}

// PanelOffset is where the settings panel opens relative to the tracker's
// top-left corner until it is dragged: just under the gear, right-aligned.
func (t *Tracker) PanelOffset() image.Point {
	l := t.layout()
	return image.Pt(l.gear.Max.X-t.PanelSize().X, l.gear.Max.Y+t.px(6))
}

// CharacterHeight is the character's height in pixels. Its width is each
// gif's own, at that height.
func (t *Tracker) CharacterHeight() int { return t.px(float64(t.charSize())) }

// ItemSize is the item display window's size in pixels.
func (t *Tracker) ItemSize() image.Point {
	n := t.px(float64(t.gs.ItemSize))
	return image.Pt(n, n)
}

// ItemOffset and CharacterOffset are where the item display and the
// character start relative to the tracker's top-left corner, until they are
// dragged somewhere else: the item under the icons and the character under
// the item.
func (t *Tracker) ItemOffset() image.Point {
	return image.Pt(t.px(margin)+t.px(itemIndent), t.layout().iconsEnd)
}

func (t *Tracker) CharacterOffset() image.Point {
	return image.Pt(t.px(margin), t.layout().iconsEnd+t.ItemSize().Y)
}

// tick returns the character to idle once the display time is up.
func (t *Tracker) tick(now time.Time) {
	if !t.resetAt.IsZero() && !now.Before(t.resetAt) {
		t.resetAt = time.Time{}
		// Back to idle on its own cycle, which talk shares.
		t.charPath, t.charTalk, t.charStart = t.charImage(idleName), "", t.started
		t.itemPath, t.nextItem = "", ""
	}
	if t.nextItem != "" && !now.Before(t.nextItemAt) {
		t.itemPath, t.itemStart, t.nextItem = t.nextItem, t.nextItemAt, ""
	}
}

// Render draws the tracker (the icons and its buttons) and returns when it
// next needs redrawing (zero if it is static until the next input). The
// image's bounds are layout().bounds, so they can start left of or above 0,0.
func (t *Tracker) Render(now time.Time) (*image.RGBA, time.Time) {
	t.tick(now)
	l := t.layout()
	img := image.NewRGBA(l.bounds)
	t.hits[SurfMain] = t.hits[SurfMain][:0]
	var next time.Time
	wake := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}

	hitFill := color.RGBA{A: minAlphaHit}
	for i, s := range t.icons {
		r := l.icons[i]
		if r.Empty() {
			continue
		}
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				img.SetRGBA(x, y, hitFill)
			}
		}
		k := s.shownStage()
		amount, fading := s.colorAmount(now)
		if fading {
			wake(now.Add(16 * time.Millisecond))
		}
		// A gif icon plays from when the tracker opened.
		frame := func(a *SizedAnim) *image.RGBA {
			f, d := a.Frame(now.Sub(t.started))
			if d > 0 {
				wake(now.Add(d))
			}
			return f
		}
		if amount < 1 {
			drawImage(img, r.Min, frame(s.grays[k]), 1)
		}
		if amount > 0 {
			drawImage(img, r.Min, frame(s.colors[k]), amount)
		}
		t.hits[SurfMain] = append(t.hits[SurfMain], hit{r: r, kind: hitIcon, idx: i})
	}

	fillRoundRect(img, l.grip, float64(t.px(5)), colChrome)
	drawGrip(img, l.grip.Inset(t.px(4)), colChromeGlyph)
	gearBg := colChrome
	if t.panelOpen {
		gearBg = colAccent
	}
	fillRoundRect(img, l.gear, float64(t.px(5)), gearBg)
	drawGear(img, l.gear.Inset(t.px(4)), colChromeGlyph)
	t.hits[SurfMain] = append(t.hits[SurfMain], hit{r: l.grip, kind: hitDrag}, hit{r: l.gear, kind: hitGear})
	return img, next
}

// RenderPanel draws the settings panel for its own window.
func (t *Tracker) RenderPanel(now time.Time) (*image.RGBA, time.Time) {
	img := image.NewRGBA(image.Rectangle{Max: t.PanelSize()})
	t.panelImg = img
	t.hits[SurfPanel] = t.hits[SurfPanel][:0]
	var next time.Time
	t.renderPanel(img, img.Rect, now, func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	})
	return img, next
}

// RenderItem draws the item display (the clicked item's gif, or the game's
// idle image) on its own; the window places it.
// The returned image may be a cached frame, so it must not be changed.
func (t *Tracker) RenderItem(now time.Time) (*image.RGBA, time.Time) {
	t.tick(now)
	// No fill: transparent parts click through to whatever is behind, such
	// as the icons.
	// Until a clicked item's delay is up, whatever was showing stays.
	path, start, until := t.game.IdlePath, t.started, time.Time{}
	if t.itemPath != "" {
		path, start, until = t.itemPath, t.itemStart, t.resetAt
	}
	if t.nextItem != "" && (until.IsZero() || t.nextItemAt.Before(until)) {
		until = t.nextItemAt
	}
	return t.animFrame(path, t.ItemSize(), start, until, now)
}

// RenderCharacter draws the character on its own; the window places it.
// The returned image may be a cached frame, so it must not be changed.
func (t *Tracker) RenderCharacter(now time.Time) (*image.RGBA, time.Time) {
	t.tick(now)
	a := t.cache.SizedHeight(t.shownChar(), t.CharacterHeight())
	if a == nil {
		return image.NewRGBA(image.Rect(0, 0, 1, 1)), t.resetAt
	}
	return t.frameOf(a, t.charStart, t.resetAt, now)
}

// shownChar is the character image to show: while talking, idle becomes
// talk and a reward its talk version, if there is one. Each pair plays from
// the same start, so switching picks up at the same point in the loop.
func (t *Tracker) shownChar() string {
	if !t.talking.Load() {
		return t.charPath
	}
	talk := t.talkPath
	if !t.resetAt.IsZero() {
		talk = t.charTalk
	}
	if talk == "" {
		return t.charPath
	}
	return talk
}

// animFrame returns the frame of the file at path that is due at now, played
// from start, and when to draw again: the next frame change or until,
// whichever comes first (zero for neither).
func (t *Tracker) animFrame(path string, size image.Point, start, until, now time.Time) (*image.RGBA, time.Time) {
	a := t.cache.Sized(path, size.X, size.Y)
	if a == nil {
		return image.NewRGBA(image.Rectangle{Max: size}), until
	}
	return t.frameOf(a, start, until, now)
}

// frameOf is animFrame for an already sized file.
func (t *Tracker) frameOf(a *SizedAnim, start, until, now time.Time) (*image.RGBA, time.Time) {
	frame, d := a.Frame(now.Sub(start))
	if d > 0 && (until.IsZero() || now.Add(d).Before(until)) {
		until = now.Add(d)
	}
	return frame, until
}

func (t *Tracker) renderPanel(img *image.RGBA, panel image.Rectangle, now time.Time, wake func(time.Time)) {
	fillRoundRect(img, panel, float64(t.px(8)), colPanel)
	strokeRoundRect(img, panel, float64(t.px(8)), t.scale, colPanelBorder)
	t.hits[SurfPanel] = append(t.hits[SurfPanel], hit{r: panel, kind: hitPanel})

	inner := panel.Inset(t.px(panelPad))
	t.renderTabs(img, image.Rect(inner.Min.X, inner.Min.Y, inner.Max.X, inner.Min.Y+t.px(tabH)))

	// Just this tab's settings.
	y := panel.Min.Y + t.panelTop()
	t.meterBar = image.Rectangle{}
	if t.tab == micSection {
		y = t.renderMicRow(img, inner, y)
	}
	for i, c := range t.controls {
		if c.section != t.tab {
			t.tracks[i] = image.Rectangle{}
			continue
		}
		y = t.renderControl(img, i, inner, y, now, wake) + t.px(12)
	}

	// The buttons stay at the bottom, under a line.
	y = panel.Max.Y - t.px(panelPad) - t.px(rowH) - 3*(t.px(12)+t.px(btnH))
	ly := y - t.px(sectionGap)/2
	fillSolid(img, image.Rect(inner.Min.X, ly, inner.Max.X, ly+max(1, t.px(1))), colPanelBorder)
	box := t.px(16)
	row := image.Rect(inner.Min.X, y, inner.Max.X, y+t.px(rowH))
	cb := image.Rect(row.Min.X, y+(row.Dy()-box)/2, row.Min.X+box, y+(row.Dy()-box)/2+box)
	if t.gs.AlwaysOnTop {
		fillRoundRect(img, cb, float64(t.px(3)), colAccent)
		drawCheck(img, cb, colOnColor)
	} else {
		strokeRoundRect(img, cb, float64(t.px(3)), 1.5*t.scale, colMuted)
	}
	drawText(img, t.face, "Always on top", cb.Max.X+t.px(8), y+row.Dy()/2, colFg)
	t.hits[SurfPanel] = append(t.hits[SurfPanel], hit{r: row, kind: hitOnTop})
	y = row.Max.Y + t.px(12)

	// Save on its own row, then Reset layout and Change game, then Exit.
	half := (inner.Dx() - t.px(6)) / 2
	save := image.Rect(inner.Min.X, y, inner.Max.X, y+t.px(btnH))
	fillRoundRect(img, save, float64(t.px(5)), colAccent)
	drawTextCentered(img, t.face, "Save", save, colOnColor)
	y = save.Max.Y + t.px(12)

	reset := image.Rect(inner.Min.X, y, inner.Min.X+half, y+t.px(btnH))
	change := image.Rect(inner.Max.X-half, y, inner.Max.X, y+t.px(btnH))
	fillRoundRect(img, reset, float64(t.px(5)), colButton)
	drawTextCentered(img, t.face, "Reset layout", reset, colFg)
	fillRoundRect(img, change, float64(t.px(5)), colButton)
	drawTextCentered(img, t.face, "Change game", change, colFg)
	y = reset.Max.Y + t.px(12)

	exit := image.Rect(inner.Min.X, y, inner.Max.X, y+t.px(btnH))
	fillRoundRect(img, exit, float64(t.px(5)), rgb(0x8a2e2e))
	drawTextCentered(img, t.face, "Exit", exit, colFg)
	t.hits[SurfPanel] = append(t.hits[SurfPanel],
		hit{r: save, kind: hitSave}, hit{r: reset, kind: hitReset},
		hit{r: change, kind: hitChangeGame}, hit{r: exit, kind: hitExit})
}

// renderTabs draws the tab row in r, each tab as wide as its label and
// together filling the row.
func (t *Tracker) renderTabs(img *image.RGBA, r image.Rectangle) {
	tabs := t.tabs()
	label := func(tab string) string {
		if l, ok := tabLabels[tab]; ok {
			return l
		}
		return tab
	}
	gap := t.px(4)
	textW := 0
	for _, tab := range tabs {
		textW += font.MeasureString(t.face, label(tab)).Ceil()
	}
	// What is left after the labels is shared out evenly as padding.
	spare := max(r.Dx()-gap*(len(tabs)-1)-textW, 0)
	x := r.Min.X
	for i, tab := range tabs {
		w := font.MeasureString(t.face, label(tab)).Ceil() + spare/len(tabs)
		if i == len(tabs)-1 {
			w = r.Max.X - x
		}
		tr := image.Rect(x, r.Min.Y, x+w, r.Max.Y)
		bg, fg := colButton, colFg
		if tab == t.tab {
			bg, fg = colAccent, colOnColor
		}
		fillRoundRect(img, tr, float64(t.px(5)), bg)
		drawTextCentered(img, t.face, fitText(t.face, label(tab), tr.Dx()-t.px(4)), tr, fg)
		t.hits[SurfPanel] = append(t.hits[SurfPanel], hit{r: tr, kind: hitTab, idx: i})
		x += w + gap
	}
}

// renderMicRow draws the mic's name and the Choose microphone button from
// y, and returns the y below them.
func (t *Tracker) renderMicRow(img *image.RGBA, inner image.Rectangle, y int) int {
	col := colFg
	if t.settings.MicID == "" || t.micNote != "" {
		col = colMuted
	}
	drawText(img, t.face, fitText(t.face, t.micLabel(), inner.Dx()), inner.Min.X, y+t.px(rowH)/2, col)
	y += t.px(rowH) + t.px(2)

	t.meterBar = image.Rect(inner.Min.X, y, inner.Max.X, y+t.px(meterH))
	t.drawMeter(img)
	y = t.meterBar.Max.Y + t.px(10)

	btn := image.Rect(inner.Min.X, y, inner.Max.X, y+t.px(btnH))
	fillRoundRect(img, btn, float64(t.px(5)), colButton)
	drawTextCentered(img, t.face, "Choose microphone", btn, colFg)
	t.hits[SurfPanel] = append(t.hits[SurfPanel], hit{r: btn, kind: hitMic})
	return btn.Max.Y + t.px(12)
}

// meterState is how far the level bar is filled, and whether it shows
// talking.
func (t *Tracker) meterState() (int, bool) {
	if !t.micOn {
		return 0, false
	}
	return int(levelFrac(math.Float64frombits(t.micLevel.Load())) * float64(t.meterBar.Dx())), t.talking.Load()
}

// meterArea is what drawMeter paints: the bar, and the threshold lines,
// which stick out above and below it.
func (t *Tracker) meterArea() image.Rectangle {
	return t.meterBar.Inset(-t.px(2)).Intersect(image.Rect(t.meterBar.Min.X, -1<<20, t.meterBar.Max.X, 1<<20))
}

// drawMeter draws the mic's level, green while the character talks, with
// lines at the open (white) and close (grey) thresholds.
func (t *Tracker) drawMeter(img *image.RGBA) {
	bg := premul(colPanel)
	area := t.meterArea().Intersect(img.Rect)
	for y := area.Min.Y; y < area.Max.Y; y++ {
		for x := area.Min.X; x < area.Max.X; x++ {
			img.SetRGBA(x, y, bg)
		}
	}
	bar := t.meterBar
	r := float64(bar.Dy()) / 2
	fillRoundRect(img, bar, r, colButton)
	t.meterFill, t.meterTalk = t.meterState()
	if t.meterFill > 0 {
		lc := colMuted
		if t.meterTalk {
			lc = colTalk
		}
		fillRoundRect(img, image.Rect(bar.Min.X, bar.Min.Y, bar.Min.X+t.meterFill, bar.Max.Y), r, lc)
	}
	k := max(1, t.px(1))
	for _, l := range []struct {
		db  int
		col color.NRGBA
	}{{min(t.gs.TalkCloseDb, t.gs.TalkOpenDb), colMuted}, {t.gs.TalkOpenDb, colFg}} {
		x := bar.Min.X + int(levelFrac(float64(l.db))*float64(bar.Dx()))
		x = min(max(x, bar.Min.X+k), bar.Max.X-k)
		fillSolid(img, image.Rect(x-k, bar.Min.Y-t.px(2), x+k, bar.Max.Y+t.px(2)), l.col)
	}
}

// RefreshMeter redraws just the level bar on the open settings panel, if
// what it shows has changed. It returns the panel and the area redrawn.
func (t *Tracker) RefreshMeter() (*image.RGBA, image.Rectangle, bool) {
	if !t.panelOpen || t.panelImg == nil || t.meterBar.Empty() {
		return nil, image.Rectangle{}, false
	}
	if fill, talk := t.meterState(); fill == t.meterFill && talk == t.meterTalk {
		return nil, image.Rectangle{}, false
	}
	t.drawMeter(t.panelImg)
	return t.panelImg, t.meterArea(), true
}

// renderControl draws "label [field] px" and a slider for control i starting
// at y, and returns the y just below it.
func (t *Tracker) renderControl(img *image.RGBA, i int, inner image.Rectangle, y int, now time.Time, wake func(time.Time)) int {
	c := t.controls[i]
	fh := t.px(fieldH)
	unitW := 0 // the units share a column, as wide as the widest
	for _, c := range t.controls {
		unitW = max(unitW, font.MeasureString(t.face, c.unit).Ceil())
	}
	fx1 := inner.Max.X - unitW - t.px(6)
	field := image.Rect(fx1-t.px(58), y, fx1, y+fh)
	drawText(img, t.face, fitText(t.face, c.label, field.Min.X-t.px(8)-inner.Min.X), inner.Min.X, y+fh/2, colFg)
	t.renderField(img, i, field, now, wake)
	drawText(img, t.face, c.unit, inner.Max.X-unitW, y+fh/2, colMuted)
	t.hits[SurfPanel] = append(t.hits[SurfPanel], hit{r: field, kind: hitSizeField, idx: i})
	y += fh + t.px(6)

	knob := t.px(8)
	sh := t.px(sliderH)
	row := image.Rect(inner.Min.X, y, inner.Max.X, y+sh)
	mid := y + sh/2
	track := image.Rect(row.Min.X+knob, mid, row.Max.X-knob, mid+1)
	t.tracks[i] = track
	frac := float64(c.get()-c.min) / float64(c.max-c.min)
	kx := float64(track.Min.X) + frac*float64(track.Dx())
	th := t.px(2)
	fillRoundRect(img, image.Rect(track.Min.X, mid-th, track.Max.X, mid+th), float64(th), colButton)
	fillRoundRect(img, image.Rect(track.Min.X, mid-th, int(kx), mid+th), float64(th), colAccent)
	kr := float64(knob)
	fillShape(img, image.Rect(int(kx-kr)-1, int(float64(mid)-kr)-1, int(kx+kr)+2, int(float64(mid)+kr)+2), colOnColor,
		func(x, y float64) bool { return math.Hypot(x-kx, y-float64(mid)) <= kr })
	t.hits[SurfPanel] = append(t.hits[SurfPanel], hit{r: row, kind: hitSlider, idx: i})
	return row.Max.Y
}

func (t *Tracker) renderField(img *image.RGBA, i int, r image.Rectangle, now time.Time, wake func(time.Time)) {
	radius := float64(t.px(5))
	fillRoundRect(img, r, radius, colField)
	border := colPanelBorder
	editing := t.editIdx == i
	txt := strconv.Itoa(t.controls[i].get())
	if editing {
		border, txt = colAccent, t.editText
	}
	strokeRoundRect(img, r, radius, math.Max(1, t.scale), border)

	tw := font.MeasureString(t.face, txt).Ceil()
	tx := r.Min.X + (r.Dx()-tw)/2
	if editing && t.editFresh && txt != "" {
		sel := image.Rect(tx-t.px(2), r.Min.Y+t.px(6), tx+tw+t.px(2), r.Max.Y-t.px(6))
		fillRoundRect(img, sel, float64(t.px(2)), withAlpha(colAccent, 0x99))
	}
	drawText(img, t.face, txt, tx, (r.Min.Y+r.Max.Y)/2, colFg)

	if editing && !t.editFresh {
		phase := now.Sub(t.caretStart) / caretBlink
		if phase%2 == 0 {
			cx := tx + tw + t.px(1)
			caret := image.Rect(cx, r.Min.Y+t.px(7), cx+max(1, t.px(1.5)), r.Max.Y-t.px(7))
			fillRoundRect(img, caret, 0, colFg)
		}
		wake(t.caretStart.Add((phase + 1) * caretBlink))
	}
}

func (t *Tracker) hitAt(s Surface, p image.Point) hit {
	hits := t.hits[s]
	for i := len(hits) - 1; i >= 0; i-- {
		if p.In(hits[i].r) {
			return hits[i]
		}
	}
	return hit{}
}

// Cursor reports what is under p so the window can pick a mouse cursor.
func (t *Tracker) Cursor(s Surface, p image.Point) hitKind {
	return t.hitAt(s, p).kind
}

func (t *Tracker) sliderValue(i, x int, track image.Rectangle) int {
	c := t.controls[i]
	frac := float64(x-track.Min.X) / float64(max(track.Dx(), 1))
	frac = math.Max(0, math.Min(1, frac))
	return c.min + int(math.Round(frac*float64(c.max-c.min)))
}

// MouseDown handles a press on surface s. On the panel, the background
// (anywhere that isn't a control) drags the panel.
func (t *Tracker) MouseDown(s Surface, p image.Point, now time.Time) Action {
	h := t.hitAt(s, p)
	if t.editIdx >= 0 && !(h.kind == hitSizeField && h.idx == t.editIdx) {
		t.commitEdit()
	}
	if s == SurfMain && t.panelOpen && h.kind != hitGear {
		t.closePanel() // a click on the tracker just closes the panel
		if h.kind != hitDrag {
			return ActNone
		}
	}
	switch h.kind {
	case hitDrag, hitPanel:
		return ActDrag
	case hitGear:
		if t.panelOpen {
			t.closePanel()
		} else {
			t.panelOpen = true
		}
	case hitIcon:
		t.pressed = h.idx
		return ActCapture
	case hitSizeField:
		if t.editIdx != h.idx {
			t.editIdx, t.editFresh = h.idx, true
			t.editText = strconv.Itoa(t.controls[h.idx].get())
		}
		t.caretStart = now
		return ActFocus
	case hitSlider:
		t.slideIdx, t.slideTrack = h.idx, t.tracks[h.idx]
		t.setControl(h.idx, t.sliderValue(h.idx, p.X, t.slideTrack))
		return ActCapture
	case hitOnTop:
		t.gs.AlwaysOnTop = !t.gs.AlwaysOnTop
		return ActTopmost
	case hitSave:
		t.closePanel()
		return ActSave
	case hitReset:
		return ActConfirmReset
	case hitChangeGame:
		t.ChangeGame = true
		t.closePanel()
		return ActClose
	case hitExit:
		return ActExit
	case hitMic:
		return ActChooseMic
	case hitTab:
		t.tab = t.tabs()[h.idx]
	}
	return ActNone
}

// MouseMove reports whether the overlay needs redrawing.
func (t *Tracker) MouseMove(p image.Point) bool {
	if t.slideIdx < 0 {
		return false
	}
	return t.setControl(t.slideIdx, t.sliderValue(t.slideIdx, p.X, t.slideTrack))
}

func (t *Tracker) MouseUp(surf Surface, p image.Point, now time.Time) {
	if t.slideIdx >= 0 {
		t.slideIdx = -1
		return
	}
	i := t.pressed
	t.pressed = -1
	if h := t.hitAt(surf, p); i < 0 || h.kind != hitIcon || h.idx != i {
		return
	}
	s := t.icons[i]
	s.advance(now)
	id := s.def.Stages[s.shownStage()].ID
	delay := time.Duration(t.gs.ItemDelayMs) * time.Millisecond
	t.nextItem, t.nextItemAt = t.gifFile(id), now.Add(delay)
	t.charPath, t.charTalk = t.rewardImages(id)
	t.charStart = now
	// One shared deadline, the reward time after the item appears: a new
	// click restarts it.
	t.resetAt = t.nextItemAt.Add(time.Duration(t.gs.RewardSeconds) * time.Second)
	t.tick(now) // with no delay, the item shows now
}

// rewardImages picks the character's reaction to icon stage id, and its
// _talk version for while talking ("" if none). The first image there is
// wins: this game's <id>, the shared <id>, this game's reward, the shared
// reward. The talk version is looked for next to it.
func (t *Tracker) rewardImages(id string) (path, talk string) {
	for _, try := range []struct{ dir, name string }{
		{t.gameDir, id}, {t.charDir, id}, {t.gameDir, rewardName}, {t.charDir, rewardName},
	} {
		if try.dir == "" {
			continue
		}
		if p := characterImage(try.dir, try.name); p != "" {
			return p, characterImage(try.dir, try.name+talkSuffix)
		}
	}
	return "", ""
}

// RightClick turns the icon at p back to grey (not collected), without
// changing what the character and item display show. It reports whether the
// overlay needs redrawing.
func (t *Tracker) RightClick(s Surface, p image.Point, now time.Time) bool {
	h := t.hitAt(s, p)
	if s != SurfMain || h.kind != hitIcon || t.icons[h.idx].stage < 0 {
		return false
	}
	t.icons[h.idx].clear(now)
	return true
}

// CaptureLost is called when the window loses the mouse mid-press.
func (t *Tracker) CaptureLost() {
	t.pressed = -1
	t.slideIdx = -1
}

// Wheel nudges a size when scrolling over its field or slider. It reports
// whether the overlay needs redrawing.
func (t *Tracker) Wheel(s Surface, p image.Point, notches int) bool {
	h := t.hitAt(s, p)
	if h.kind != hitSizeField && h.kind != hitSlider {
		return false
	}
	c := t.controls[h.idx]
	changed := t.setControl(h.idx, c.get()+notches*c.step)
	if t.editIdx == h.idx {
		t.editText, t.editFresh = strconv.Itoa(c.get()), true
	}
	return changed
}

// Key handles a key press while a size field is focused. It reports whether
// the key was used.
func (t *Tracker) Key(vk int, now time.Time) bool {
	if t.editIdx < 0 {
		return false
	}
	c := t.controls[t.editIdx]
	t.caretStart = now
	switch vk {
	case vkReturn:
		t.commitEdit()
	case vkEscape:
		t.editIdx = -1
	case vkUp, vkDown:
		d := c.step
		if vk == vkDown {
			d = -d
		}
		t.setControl(t.editIdx, c.get()+d)
		t.editText, t.editFresh = strconv.Itoa(c.get()), true
	case vkBack:
		if t.editFresh {
			t.editText = ""
		} else if t.editText != "" {
			t.editText = t.editText[:len(t.editText)-1]
		}
		t.editFresh = false
	default:
		return false
	}
	return true
}

// Char handles a typed character while a size field is focused.
func (t *Tracker) Char(r rune, now time.Time) bool {
	if t.editIdx < 0 {
		return false
	}
	c := t.controls[t.editIdx]
	// A minus sign starts a negative value, where the control has them.
	minus := r == '-' && c.min < 0
	if !minus && (r < '0' || r > '9') {
		return false
	}
	if t.editFresh {
		t.editText, t.editFresh = "", false
	}
	switch {
	case minus:
		if t.editText == "" {
			t.editText = "-"
		}
	case len(t.editText) < max(len(strconv.Itoa(c.max)), len(strconv.Itoa(c.min))):
		t.editText += string(r)
	}
	t.caretStart = now
	return true
}

// FocusLost commits a half-typed size when the overlay loses focus.
func (t *Tracker) FocusLost() {
	if t.editIdx >= 0 {
		t.commitEdit()
	}
}

func (t *Tracker) commitEdit() {
	i := t.editIdx
	t.editIdx = -1
	if n, err := strconv.Atoi(t.editText); err == nil {
		t.setControl(i, n)
	}
}
