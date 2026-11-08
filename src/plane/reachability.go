package plane

import (
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

// The private WeakMap makes each marker reachable only through its key.
// This observes JavaScript roots without retaining the watched value or
// waiting for a Go garbage collection.
type reachability struct {
	table, get, set moejs.Value
	epoch           uint64
	measuring       bool
}

type reachabilityMark struct {
	owner *reachability
	epoch uint64
}

func (m *reachabilityMark) ReportLive(_ func(moejs.Value), addBytes func(int)) {
	addBytes(16)
	if m.owner.measuring {
		m.epoch = m.owner.epoch
	}
}

func newReachability(r *moejs.Realm) (*reachability, error) {
	constructor, err := r.Global.GetProp(r, r.KeyFromGoString("WeakMap"))
	if err != nil {
		return nil, err
	}
	table, err := r.Construct(constructor, nil, constructor.AsObject())
	if err != nil {
		return nil, err
	}
	get, err := table.AsObject().GetProp(r, r.KeyFromGoString("get"))
	if err != nil {
		return nil, err
	}
	set, err := table.AsObject().GetProp(r, r.KeyFromGoString("set"))
	if err != nil {
		return nil, err
	}
	state := &reachability{table: table, get: get, set: set}
	r.AddLiveRoots(func(add func(moejs.Value)) {
		add(state.table)
		add(state.get)
		add(state.set)
	})
	return state, nil
}

func (state *reachability) watch(r *moejs.Realm, target moejs.Value) (*reachabilityMark, error) {
	value, err := r.Call(state.get, state.table, []moejs.Value{target})
	if err != nil {
		return nil, err
	}
	if value.IsObject() {
		return value.AsObject().Internal().(*reachabilityMark), nil
	}
	marker := &reachabilityMark{owner: state}
	object := r.NewObject()
	object.SetInternal(marker)
	if _, err := r.Call(state.set, state.table, []moejs.Value{target, engine.ObjectValue(object)}); err != nil {
		return nil, err
	}
	return marker, nil
}

func (s *reachability) measure(r *moejs.Realm) bool {
	if s == nil || s.measuring || r.Interrupted() {
		return false
	}
	s.epoch++
	s.measuring = true
	defer func() { s.measuring = false }()
	return r.MeasureLive(nil) > 0 && !r.Interrupted()
}

func (m *reachabilityMark) live() bool {
	return m.epoch == m.owner.epoch
}
