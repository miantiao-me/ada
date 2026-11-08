(function (native, constructor) {
  "use strict";
  const apply = Reflect.apply;
  const { create, defineProperty, getPrototypeOf } = Object;
  const suppress = SuppressedError;
  const resolve = Promise.resolve.bind(Promise);
  const reject = Promise.reject.bind(Promise);
  const ignore = () => undefined;
  const dispose = Symbol("Symbol.dispose");
  const asyncDispose = Symbol("Symbol.asyncDispose");
  defineProperty(Symbol, "dispose", { value: dispose });
  defineProperty(Symbol, "asyncDispose", { value: asyncDispose });

  function defineMethod(target, key, value) {
    defineProperty(target, key, { value, writable: true, configurable: true });
  }

  function isObject(value) {
    return (typeof value === "object" && value !== null) || typeof value === "function";
  }

  function getIteratorReturn(iterator) {
    if (iterator === null || iterator === undefined) {
      throw new TypeError("cannot read property 'return' of " + iterator);
    }
    const method = iterator.return;
    if (method !== undefined && typeof method !== "function") throw new TypeError("not a function");
    return method;
  }

  const iterator = getPrototypeOf(getPrototypeOf([][Symbol.iterator]()));
  const asyncIterator = getPrototypeOf(getPrototypeOf(getPrototypeOf((async function* () {})())));
  defineMethod(iterator, dispose, native("[Symbol.dispose]", 0, function () {
    const method = getIteratorReturn(this);
    if (method !== undefined) return apply(method, this, []);
  }));
  defineMethod(asyncIterator, asyncDispose, native("[Symbol.asyncDispose]", 0, function () {
    let result;
    try {
      const method = getIteratorReturn(this);
      if (method === undefined) return resolve();
      result = apply(method, this, []);
    } catch (error) {
      return reject(error);
    }
    return resolve(result).then(ignore);
  }));

  function installStack(name, asynchronous) {
    const state = new WeakMap();
    const getState = state.get.bind(state);
    const setState = state.set.bind(state);
    const prototype = {};
    const ctor = constructor(name, prototype, function () {
      setState(this, { disposed: false, resources: null });
    }, false);
    defineProperty(ctor, "prototype", { value: prototype });

    function lookup(receiver) {
      const current = getState(receiver);
      if (!current) throw new TypeError(name + " object expected");
      return current;
    }

    function pending(receiver) {
      const current = lookup(receiver);
      if (current.disposed) throw new ReferenceError("DisposableStack has been disposed");
      return current;
    }

    function take(receiver) {
      const current = lookup(receiver);
      if (current.disposed) return null;
      const resources = current.resources;
      current.disposed = true;
      current.resources = null;
      return resources;
    }

    function push(current, run) {
      current.resources = { run, next: current.resources };
    }

    function disposeSync() {
      let failed = false;
      let previous;
      for (let resource = take(this); resource; resource = resource.next) {
        try {
          resource.run();
        } catch (error) {
          previous = failed ? new suppress(error, previous) : error;
          failed = true;
        }
      }
      if (failed) throw previous;
    }

    function disposeAsync() {
      let resources;
      try {
        resources = take(this);
      } catch (error) {
        return reject(error);
      }
      if (!resources) return resolve();
      // The first call runs before disposeAsync returns, while each later call awaits its predecessor.
      let chain;
      try {
        chain = resolve(resources.run());
      } catch (error) {
        chain = reject(error);
      }
      for (let resource = resources.next; resource; resource = resource.next) {
        const run = resource.run;
        chain = chain.then(run, previous => {
          if (run === ignore) throw previous;
          let result;
          try {
            result = run();
          } catch (error) {
            throw new suppress(error, previous);
          }
          return resolve(result).then(() => { throw previous; }, error => { throw new suppress(error, previous); });
        });
      }
      return chain.then(ignore);
    }

    defineMethod(prototype, "adopt", native("adopt", 2, function (value, onDispose) {
      const current = pending(this);
      if (typeof onDispose !== "function") throw new TypeError("not a function");
      push(current, () => apply(onDispose, undefined, [value]));
      return value;
    }));
    defineMethod(prototype, "defer", native("defer", 1, function (onDispose) {
      const current = pending(this);
      if (typeof onDispose !== "function") throw new TypeError("not a function");
      push(current, () => apply(onDispose, undefined, []));
    }));
    const disposeName = asynchronous ? "disposeAsync" : "dispose";
    const disposeMethod = native(disposeName, 0, asynchronous ? disposeAsync : disposeSync);
    defineMethod(prototype, disposeName, disposeMethod);
    defineMethod(prototype, "move", native("move", 0, function () {
      pending(this);
      const moved = create(prototype);
      setState(moved, { disposed: false, resources: take(this) });
      return moved;
    }));
    defineMethod(prototype, "use", native("use", 1, function (value) {
      const current = pending(this);
      if (value === null || value === undefined) {
        if (asynchronous) push(current, ignore);
        return value;
      }
      if (!isObject(value)) throw new TypeError("not an object");
      const method = asynchronous ? value[asyncDispose] : undefined;
      const fallback = method === undefined || method === null;
      const onDispose = fallback ? value[dispose] : method;
      if (typeof onDispose !== "function") throw new TypeError("property is not a function");
      push(current, () => {
        const result = apply(onDispose, value, []);
        if (!fallback) return result;
      });
      return value;
    }));
    defineProperty(prototype, "disposed", {
      get: native("get disposed", 0, function () { return lookup(this).disposed; }),
      configurable: true,
    });
    defineMethod(prototype, asynchronous ? asyncDispose : dispose, disposeMethod);
    defineProperty(prototype, Symbol.toStringTag, { value: name, configurable: true });
    defineMethod(prototype, "constructor", ctor);
    defineMethod(globalThis, name, ctor);
  }

  installStack("DisposableStack", false);
  installStack("AsyncDisposableStack", true);
})
