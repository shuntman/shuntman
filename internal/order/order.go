// Package order is the machine order: which machine a repository's jobs go to
// first. A person sets it on one machine (shuntman order), the pool there keeps
// it in its state directory and publishes it in the repository variable VarName
// of each repository it serves, and every pool reads it from there.
package order

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shuntman/shuntman/internal/machine"
)

// VarName is the repository variable that carries the order.
const VarName = "SHUNTMAN_ORDER"

const (
	fileName    = "order.json"
	maxMachines = 16
)

// Order is an order as a person set it at SetMS, in Unix milliseconds: the
// machines' heartbeat names, the preferred first. With no machine it says that
// there is no order; the zero Order was never set.
type Order struct {
	SetMS    int64    `json:"set_ms"`
	Machines []string `json:"machines"`
}

// Check refuses a list no order can have.
func Check(machines []string) error {
	if len(machines) > maxMachines {
		return fmt.Errorf("%d machines, at most %d", len(machines), maxMachines)
	}
	for i, m := range machines {
		if !machine.ValidVarMachine(m) {
			return fmt.Errorf("%q must be 1 to 12 of A-Z and 0-9", m)
		}
		if slices.Contains(machines[:i], m) {
			return fmt.Errorf("%q is listed twice", m)
		}
	}
	return nil
}

// Compare orders two machines: by place, and one that is not listed after the
// listed ones, by name.
func (o Order) Compare(a, b string) int {
	rank := func(m string) int {
		if i := slices.Index(o.Machines, m); i >= 0 {
			return i
		}
		return len(o.Machines)
	}
	return cmp.Or(cmp.Compare(rank(a), rank(b)), strings.Compare(a, b))
}

// Var is the variable's value, "<set_ms> NAME NAME".
func (o Order) Var() string {
	return strings.Join(append([]string{fmt.Sprintf("%013d", o.SetMS)}, o.Machines...), " ")
}

// varRE is the one shape ParseVar accepts. Any repository writer can set the
// variable, so anything else is no order.
var varRE = regexp.MustCompile(`\A[0-9]{13}( [A-Z0-9]{1,12}){0,16}\z`)

// ParseVar reads the variable's value: the zero Order for one of another shape,
// with a name twice, or set over machine.MaxAhead after now. An order from the
// future would otherwise stand against every later one.
func ParseVar(v string, now time.Time) Order {
	if !varRE.MatchString(v) {
		return Order{}
	}
	f := strings.Fields(v)
	ms, _ := strconv.ParseInt(f[0], 10, 64)
	if Check(f[1:]) != nil || ahead(ms, now) {
		return Order{}
	}
	return Order{SetMS: ms, Machines: f[1:]}
}

func ahead(ms int64, now time.Time) bool {
	return ms > now.Add(machine.MaxAhead*time.Second).UnixMilli()
}

// Load reads the order kept in dir, the zero Order when there is none, or one
// set while the clock was ahead, which no machine follows either (ParseVar).
func Load(dir string, now time.Time) (Order, error) {
	path := filepath.Join(dir, fileName)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Order{}, nil
	}
	var o Order
	if err == nil {
		err = json.Unmarshal(b, &o)
	}
	if err == nil {
		err = Check(o.Machines)
	}
	if err != nil {
		return Order{}, fmt.Errorf("reading the machine order in %s: %w", path, err)
	}
	if ahead(o.SetMS, now) {
		return Order{}, nil
	}
	return o, nil
}

// Store keeps machines in dir as the order set at now, always later than the
// one it replaces. A reader sees the old file or the new one.
func Store(dir string, machines []string, now time.Time) (Order, error) {
	if err := Check(machines); err != nil {
		return Order{}, err
	}
	old, err := Load(dir, now)
	if err != nil {
		return Order{}, err
	}
	o := Order{SetMS: max(now.UnixMilli(), old.SetMS+1), Machines: append([]string{}, machines...)}
	b, err := json.Marshal(o)
	if err != nil {
		return Order{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Order{}, err
	}
	f, err := os.CreateTemp(dir, fileName+".") // mode 0600
	if err != nil {
		return Order{}, err
	}
	_, err = f.Write(append(b, '\n'))
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(f.Name(), filepath.Join(dir, fileName))
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return Order{}, fmt.Errorf("keeping the machine order: %w", err)
	}
	return o, nil
}
