package plane

import (
	"fmt"

	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
)

func (v *Isolate) installRuntimeGlobals() error {
	rt, realm := v.rt, v.rt.Realm()
	extra := []string{"Intl", "TextDecoder", "TextEncoder", "structuredClone", "setImmediate", "clearImmediate"}
	// Materialize lazy builtins so a later lookup cannot recreate a deleted global.
	for _, name := range extra {
		if _, err := realm.Global.GetProp(realm, realm.KeyFromGoString(name)); err != nil {
			return err
		}
	}
	for _, name := range extra {
		if err := realm.Global.DeletePropertyOrThrow(realm, realm.KeyFromGoString(name)); err != nil {
			return err
		}
	}

	origin, err := monotonicMilliseconds()
	if err != nil {
		return fmt.Errorf("read JavaScript performance clock: %w", err)
	}
	performance := realm.NewObject()
	now := rt.Function("now", 0, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
		current, err := monotonicMilliseconds()
		return engine.NumberValue(current - origin), err
	})
	for _, prop := range []struct {
		name  string
		value moejs.Value
	}{{"now", now}, {"timeOrigin", engine.NumberValue(origin)}} {
		desc := engine.DataDescriptor(prop.value, 0)
		desc.SetEnumerable(true)
		if err := performance.DefinePropertyOrThrow(realm, realm.KeyFromGoString(prop.name), desc); err != nil {
			return err
		}
	}
	if err := rt.SetGlobal("performance", engine.ObjectValue(performance)); err != nil {
		return err
	}
	stacks, err := installErrorConstructors(realm)
	if err != nil {
		return err
	}
	v.stacks = stacks
	v.reachability, err = newReachability(realm)
	if err != nil {
		return err
	}
	if err := v.installExceptionAdapter(rt); err != nil {
		return err
	}
	if err := v.installInternalCallbacks(realm); err != nil {
		return err
	}
	if err := bindRuntimeFunction(rt, finalizerBinding, rt.Function(finalizerFrame, 0,
		func(r *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			return moejs.Undefined(), v.queueGuestJobs(r)
		})); err != nil {
		return err
	}
	if err := v.installJSON(realm); err != nil {
		return err
	}
	if err := installDisposableStacks(rt); err != nil {
		return err
	}
	if err := installResourceScope(rt); err != nil {
		return err
	}
	if err := installIterator(rt); err != nil {
		return err
	}
	if err := installCollectionBuiltins(rt); err != nil {
		return err
	}
	if err := installLocaleMethods(realm); err != nil {
		return err
	}
	if _, err := realm.Global.GetProp(realm, realm.KeyFromGoString("BigInt")); err != nil {
		return err
	}
	if err := realm.BigIntPrototype.DeletePropertyOrThrow(realm, realm.KeyFromGoString("toLocaleString")); err != nil {
		return err
	}
	if err := installRegExpEscape(realm); err != nil {
		return err
	}
	if err := installFunctionSource(realm); err != nil {
		return err
	}
	return installDOMException(realm, stacks)
}

func defineRuntimeProperty(realm *moejs.Realm, obj *engine.Object, name string, value moejs.Value) error {
	desc := engine.DataDescriptor(value, 0)
	desc.SetWritable(true)
	desc.SetConfigurable(true)
	return obj.DefinePropertyOrThrow(realm, realm.KeyFromGoString(name), desc)
}
