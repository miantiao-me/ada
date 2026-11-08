package plane

import (
	"sync"

	"github.com/MoeForge/moejs"
)

const collectionBuiltins = `
(wrapMethod => {
  "use strict";
  const apply = Reflect.apply;
  const keyFor = Symbol.keyFor;
  const Type = TypeError;

  function install(prototype, className, weak) {
    const { get, has, set, delete: remove } = prototype;

    function insert(collection, key, value, computed) {
      let found;
      try {
        found = apply(has, collection, [key]);
      } catch (error) {
        if (!(error instanceof Type)) throw error;
        throw new Type(className + " object expected");
      }
      if (computed && typeof value !== "function") throw new Type("not a function");
      if (weak && !(
        (key !== null && typeof key === "object") || typeof key === "function" ||
        (typeof key === "symbol" && keyFor(key) === undefined)
      )) throw new Type("invalid value used as WeakMap key");
      if (found) return apply(get, collection, [key]);

      if (computed) {
        value = apply(value, undefined, [key === 0 ? 0 : key]);
        // QuickJS appends the computed entry even when the callback inserted that key.
        apply(remove, collection, [key]);
      }
      apply(set, collection, [key, value]);
      return value;
    }

    Object.defineProperties(prototype, {
      getOrInsert: {
        value: wrapMethod("getOrInsert", 2, function (key, value) { return insert(this, key, value, false); }),
        writable: true, configurable: true,
      },
      getOrInsertComputed: {
        value: wrapMethod("getOrInsertComputed", 2, function (key, callback) { return insert(this, key, callback, true); }),
        writable: true, configurable: true,
      },
    });
  }

  install(Map.prototype, "Map", false);
  install(WeakMap.prototype, "WeakMap", true);
})
`

var compileCollectionBuiltins = sync.OnceValues(func() (*moejs.Script, error) {
	return moejs.CompileScript("ada:collections", collectionBuiltins)
})

func installCollectionBuiltins(rt *moejs.Runtime) error {
	script, err := compileCollectionBuiltins()
	if err != nil {
		return err
	}
	return installBuiltinScript(rt, script)
}
