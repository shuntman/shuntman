package power

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"time"

	"github.com/ebitengine/purego"
)

// Watch registers with macOS for the system's sleeps and wakes, for the life of
// the process. The release is built without cgo, hence purego.
func Watch() (<-chan Event, error) {
	iokit, err := purego.Dlopen("/System/Library/Frameworks/IOKit.framework/IOKit", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, err
	}
	var (
		register func(refcon uintptr, port *uintptr, callback uintptr, notifier *uint32) uint32
		deliver  func(port, queue uintptr)
		allow    func(root uint32, id uintptr) int32
		newQueue func(label string, attr uintptr) uintptr
	)
	purego.RegisterLibFunc(&register, iokit, "IORegisterForSystemPower")
	purego.RegisterLibFunc(&deliver, iokit, "IONotificationPortSetDispatchQueue")
	purego.RegisterLibFunc(&allow, iokit, "IOAllowPowerChange")
	purego.RegisterLibFunc(&newQueue, purego.RTLD_DEFAULT, "dispatch_queue_create")

	var port uintptr
	var root, notifier uint32
	n := &notices{out: make(chan Event, 4), full: fullyAwake}
	n.allow = func(id uintptr) { allow(root, id) }
	root = register(0, &port, purego.NewCallback(func(_ uintptr, _, kind uint32, id uintptr) { n.message(kind, id) }), &notifier)
	if root == 0 {
		return nil, errors.New("IORegisterForSystemPower failed")
	}
	deliver(port, newQueue("shuntman.power", 0)) // nothing is called back before this
	go func() {
		for range time.Tick(lookEvery) {
			n.look()
		}
	}()
	return n.out, nil
}

var capabilities = regexp.MustCompile(`"System Capabilities" = ([0-9]+)`)

// fullyAwake reads what the power management root says the system can do now:
// its graphics bit, 2, is off in a maintenance wake. Unreadable is no.
func fullyAwake() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "/usr/sbin/ioreg", "-rd1", "-c", "IOPMrootDomain").Output()
	m := capabilities.FindSubmatch(out)
	if m == nil {
		return false
	}
	bits, _ := strconv.Atoi(string(m[1]))
	return bits&2 != 0
}
