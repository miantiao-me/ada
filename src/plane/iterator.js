(function (native, constructor) {
  "use strict";
  const { create, defineProperty, getPrototypeOf, hasOwn } = Object;
  const { apply, ownKeys } = Reflect;
  const { TypeError, RangeError } = globalThis;
  const { isFinite, isInteger, isNaN, MAX_SAFE_INTEGER } = Number;
  const trunc = Math.trunc;
  const bind = Function.prototype.call.bind(Function.prototype.bind);
  const isPrototypeOf = Function.prototype.call.bind(Object.prototype.isPrototypeOf);
  const enumerable = Function.prototype.call.bind(Object.prototype.propertyIsEnumerable);
  const shift = Function.prototype.call.bind(Array.prototype.shift);
  const iterator = Symbol.iterator;
  const tag = Symbol.toStringTag;
  const dispose = Symbol.dispose;
  const prototype = getPrototypeOf(getPrototypeOf([][iterator]()));
  const iteratorDispose = prototype[dispose];
  delete prototype[iterator];
  delete prototype[dispose];
  const Iterator = constructor("Iterator", prototype, undefined, true);

  function method(target, key, fn) {
    defineProperty(target, key, { value: fn, writable: true, configurable: true });
  }

  function append(array, value) {
    defineProperty(array, array.length, { value, writable: true, configurable: true, enumerable: true });
  }

  function isObject(value) {
    return value !== null && (typeof value === "object" || typeof value === "function");
  }

  function checkObject(value) {
    if (!isObject(value)) throw new TypeError("not an object");
    return value;
  }

  function checkFunction(fn) {
    if (typeof fn !== "function") throw new TypeError("not a function");
    return fn;
  }

  function invoke(fn, receiver, args = []) {
    return apply(checkFunction(fn), receiver, args);
  }

  function open(object, fn) {
    return checkObject(invoke(fn, object));
  }

  function flatten(object) {
    const fn = object[iterator];
    return fn == null ? checkObject(object) : open(object, fn);
  }

  function record(object) {
    return { object, next: object.next };
  }

  function read(object, fn, args) {
    const result = invoke(fn, object, args);
    if (!isObject(result)) throw new TypeError("iterator must return an object");
    return result;
  }

  const done = () => ({ value: undefined, done: true });
  const yieldValue = value => ({ value, done: false });

  function step(source, args) {
    const result = read(source.object, source.next, args);
    return result.done ? done() : yieldValue(result.value);
  }

  function close(object) {
    const fn = object.return;
    if (fn != null) checkObject(invoke(fn, object));
  }

  function closePreserving(object, error) {
    try { close(object); } catch {}
    throw error;
  }

  function checked(object, validation) {
    checkObject(object);
    try { return validation(); } catch (error) { closePreserving(object, error); }
  }

  const wrapPrototype = create(prototype);
  const wrappers = new WeakMap();
  const getWrapper = bind(WeakMap.prototype.get, wrappers);
  const setWrapper = bind(WeakMap.prototype.set, wrappers);

  function wrapped(object) {
    const source = getWrapper(object);
    if (!source) throw new TypeError("Iterator Wrap object expected");
    return source;
  }

  method(wrapPrototype, "next", native("next", 0, function (...args) {
    return step(wrapped(this), args);
  }));
  method(wrapPrototype, "return", native("return", 0, function (...args) {
    const { object } = wrapped(this);
    const fn = object.return;
    return fn == null ? done() : read(object, fn, args);
  }));

  function from(value) {
    if (!isObject(value) && typeof value !== "string") throw new TypeError("Iterator.from called on non-object");
    const source = record(flatten(value));
    if (isPrototypeOf(prototype, source.object)) return source.object;
    const wrapper = create(wrapPrototype);
    setWrapper(wrapper, source);
    return wrapper;
  }

  const helperPrototype = create(prototype);
  const helpers = new WeakMap();
  const getHelper = bind(WeakMap.prototype.get, helpers);
  const setHelper = bind(WeakMap.prototype.set, helpers);

  function runHelper(object, ending) {
    const state = getHelper(object);
    if (!state) throw new TypeError("Iterator Helper object expected");
    if (state.running) throw new TypeError(state.runningMessage);
    if (state.done) return done();
    state.running = true;
    try {
      if (ending) {
        state.close();
        return done();
      }
      const result = state.advance(state);
      state.done ||= result.done;
      return result;
    } catch (error) {
      state.done = true;
      throw error;
    } finally {
      state.running = false;
      if (ending) state.done = true;
      if (state.done) state.advance = state.close = undefined;
    }
  }

  method(helperPrototype, "next", native("next", 0, function () { return runHelper(this, false); }));
  method(helperPrototype, "return", native("return", 0, function () { return runHelper(this, true); }));
  defineProperty(helperPrototype, tag, { value: "Iterator Helper", configurable: true });

  function helper(advance, close, runningMessage = "cannot invoke a running iterator") {
    const object = create(helperPrototype);
    setHelper(object, { advance, close, done: false, running: false, runningMessage });
    return object;
  }

  function concat(...items) {
    const sources = [];
    for (let index = 0; index < items.length; index++) {
      const item = checkObject(items[index]);
      append(sources, { item, fn: checkFunction(item[iterator]) });
    }
    let index = 0, source;
    return helper(() => {
      while (index < sources.length) {
        if (!source) {
          const { item, fn } = sources[index];
          source = record(open(item, fn));
        }
        const result = step(source);
        if (!result.done) return result;
        source = undefined;
        sources[index++] = undefined;
      }
      return done();
    }, () => { if (source) close(source.object); }, "already running");
  }

  function callCallback(object, callback, args) {
    try { return apply(callback, undefined, args); }
    catch (error) { closePreserving(object, error); }
  }

  function mapped(object, callback, filter) {
    checked(object, () => checkFunction(callback));
    const source = record(object);
    let index = 0;
    return helper(() => {
      for (;;) {
        const item = step(source);
        if (item.done) return item;
        const value = callCallback(object, callback, [item.value, index++]);
        if (!filter) return yieldValue(value);
        if (value) return item;
      }
    }, () => close(object));
  }

  function flatMap(callback) {
    const object = this;
    checked(object, () => checkFunction(callback));
    const source = record(object);
    let index = 0, inner;
    return helper(() => {
      for (;;) {
        if (inner === undefined) {
          const item = step(source);
          if (item.done) return item;
          try {
            inner = flatten(checkObject(apply(callback, undefined, [item.value, index++])));
          } catch (error) {
            closePreserving(object, error);
          }
        }
        let item;
        try { item = step(record(inner)); }
        catch (error) { closePreserving(object, error); }
        if (!item.done) return item;
        try { close(inner); } catch {}
        inner = undefined;
      }
    }, () => {
      if (inner !== undefined) {
        try { close(inner); }
        catch (error) { closePreserving(object, error); }
      }
      close(object);
    });
  }

  function toLimit(value) {
    if (typeof value === "bigint") throw new TypeError("cannot convert BigInt to number");
    if (typeof value === "symbol") throw new TypeError("cannot convert symbol to number");
    const number = +value;
    if (isNaN(number) || (isFinite(number) && number > MAX_SAFE_INTEGER) || trunc(number) < 0) {
      throw new RangeError("must be positive");
    }
    return isFinite(number) ? trunc(number) : MAX_SAFE_INTEGER;
  }

  function limited(object, limit, take) {
    let count = checked(object, () => toLimit(limit));
    const source = record(object);
    return helper(() => {
      if (take) {
        if (count-- > 0) return step(source);
        close(object);
        return done();
      }
      while (count > 0) {
        count--;
        const item = step(source);
        if (item.done) return item;
      }
      return step(source);
    }, () => close(object));
  }

  function groups(object, length, windows, undersized) {
    checked(object, () => {
      const name = windows ? "windowSize" : "chunkSize";
      if (!isInteger(length)) throw new TypeError(name + " is not an integral number");
      if (length < 1 || length > 0xffffffff) throw new RangeError(name + " out of range");
      if (windows && undersized !== undefined && undersized !== "allow-partial" && undersized !== "only-full") {
        throw new TypeError("bad undersized option");
      }
    });
    const source = record(object);
    let buffer = [];
    return helper(state => {
      for (;;) {
        const item = step(source);
        if (item.done) {
          state.done = true;
          if (!buffer.length || (windows && (buffer.length === length || undersized !== "allow-partial"))) return item;
          return yieldValue(buffer);
        }
        if (windows && buffer.length === length) shift(buffer);
        append(buffer, item.value);
        if (buffer.length !== length) continue;
        if (!windows) {
          const result = buffer;
          buffer = [];
          return yieldValue(result);
        }
        const copy = [];
        for (let index = 0; index < length; index++) append(copy, buffer[index]);
        return yieldValue(copy);
      }
    }, () => close(object));
  }

  function consume(object, callback, mode) {
    checked(object, () => checkFunction(callback));
    const source = record(object);
    for (let index = 0;; index++) {
      const item = step(source);
      if (item.done) {
        if (mode === "some") return false;
        if (mode === "every") return true;
        return;
      }
      const value = callCallback(object, callback, [item.value, index]);
      if (mode === "forEach" || (mode === "every" ? value : !value)) continue;
      close(object);
      if (mode === "find") return item.value;
      return mode === "some";
    }
  }

  function includes(value, skip = 0) {
    const object = this;
    let left = checked(object, () => {
      if (typeof skip !== "number") throw new TypeError("not a number");
      if (isNaN(skip) || (isFinite(skip) && !isInteger(skip))) throw new TypeError("not an integral number");
      if (skip < 0 || (isFinite(skip) && skip > MAX_SAFE_INTEGER)) throw new RangeError("must be positive");
      return isFinite(skip) ? skip : MAX_SAFE_INTEGER;
    });
    const source = record(object);
    for (;;) {
      const item = step(source);
      if (item.done) return false;
      if (left > 0) {
        left--;
      } else if (item.value === value || (isNaN(item.value) && isNaN(value))) {
        close(object);
        return true;
      }
    }
  }

  function toString(value) {
    if (typeof value === "symbol") throw new TypeError("cannot convert symbol to string");
    return `${value}`;
  }

  function join(separator) {
    const object = this;
    const delimiter = checked(object, () => separator === undefined ? "," : toString(separator));
    const source = record(object);
    let result = "";
    for (let index = 0;; index++) {
      const item = step(source);
      if (item.done) return result;
      if (index) result += delimiter;
      try {
        if (item.value != null) result += toString(item.value);
      } catch (error) {
        closePreserving(object, error);
      }
    }
  }

  function reduce(callback, initial) {
    const object = this;
    checked(object, () => checkFunction(callback));
    const source = record(object);
    let index = 0;
    if (arguments.length < 2) {
      const first = step(source);
      if (first.done) throw new TypeError("empty iterator");
      index++;
      initial = first.value;
    }
    for (;; index++) {
      const item = step(source);
      if (item.done) return initial;
      initial = callCallback(object, callback, [initial, item.value, index]);
    }
  }

  function toArray() {
    const source = record(checkObject(this));
    const result = [];
    for (;;) {
      const item = step(source);
      if (item.done) return result;
      append(result, item.value);
    }
  }

  function zipObject(value, message) {
    if (typeof value !== "object" || value === null) throw new TypeError(message);
  }

  function closeZip(object) {
    try {
      const fn = object?.return;
      if (fn) invoke(fn, object);
    } catch (error) {
      return error;
    }
  }

  function closeZipInputs(inputs) {
    let error;
    for (let index = inputs.length - 1; index >= 0; index--) {
      const input = inputs[index];
      const raised = closeZip(input.object);
      input.object = undefined;
      error ||= raised;
    }
    return error;
  }

  function zipIterator(iterables, options, keyed) {
    zipObject(iterables, "bad iterables");
    if (options !== undefined) zipObject(options, "bad options");
    const mode = options?.mode;
    const kind = mode === undefined ? "shortest" : mode;
    if (kind !== "shortest" && kind !== "longest" && kind !== "strict") throw new TypeError("bad mode");
    const padding = kind === "longest" ? options?.padding : undefined;
    if (padding !== undefined) zipObject(padding, "bad padding");

    const inputs = [];
    let outer, padIterator;
    function add(value, key) {
      zipObject(value, "bad iterator");
      const fn = value[iterator];
      const object = fn ? invoke(fn, value) : value;
      const input = { object, key, next: undefined, pad: undefined };
      if (keyed) append(inputs, input);
      input.next = object.next;
      if (!keyed) append(inputs, input);
    }

    try {
      if (keyed) {
        const keys = ownKeys(iterables);
        for (let index = 0; index < keys.length; index++) {
          const key = keys[index];
          if (!enumerable(iterables, key)) continue;
          const value = iterables[key];
          if (value !== undefined) add(value, key);
        }
        if (padding !== undefined) {
          for (let index = 0; index < inputs.length; index++) {
            const input = inputs[index];
            input.pad = padding[input.key];
          }
        }
      } else {
        outer = invoke(iterables[iterator], iterables);
        const next = outer.next;
        for (;;) {
          let item;
          try { item = invoke(next, outer); }
          catch (error) { outer = undefined; throw error; }
          if (item.done) break;
          add(item.value, inputs.length);
        }
        outer = undefined;
        if (padding !== undefined) {
          padIterator = invoke(padding[iterator], padding);
          const nextPad = padIterator.next;
          let exhausted = false;
          for (let index = 0; index < inputs.length; index++) {
            let value;
            try {
              const item = invoke(nextPad, padIterator);
              exhausted = item.done;
              value = item.value;
            } catch (error) {
              padIterator = undefined;
              throw error;
            }
            if (exhausted) break;
            inputs[index].pad = value;
          }
          const pendingPad = padIterator;
          padIterator = undefined;
          if (!exhausted) {
            const error = closeZip(pendingPad);
            if (error) throw error;
          }
        }
      }
    } catch (error) {
      closeZipInputs(inputs);
      closeZip(outer);
      closeZip(padIterator);
      throw error;
    }

    let state = "new";
    let alive = inputs.length;
    const next = () => {
      if (state === "done") return done();
      if (state === "running") throw new TypeError("running zipper");
      state = "running";
      const values = keyed ? create(null) : [];
      let yielded = 0, ended = 0;
      function addValue(key, value) {
        if (keyed) values[key] = value;
        else append(values, value);
      }
      function mismatch() {
        closeZipInputs(inputs);
        throw new TypeError("mismatched inputs");
      }
      for (let index = 0; index < inputs.length; index++) {
        const input = inputs[index];
        if (!input.object) {
          addValue(input.key, input.pad);
          continue;
        }
        let item;
        try { item = invoke(input.next, input.object); }
        catch (error) {
          input.object = undefined;
          closeZipInputs(inputs);
          throw error;
        }
        if (!item.done) {
          if (kind === "strict" && ended) mismatch();
          addValue(input.key, item.value);
          yielded++;
          continue;
        }
        input.object = undefined;
        alive--;
        ended++;
        if (kind === "strict") {
          if (yielded) mismatch();
        } else if (kind === "shortest") {
          const error = closeZipInputs(inputs);
          if (error) throw error;
          break;
        } else {
          if (!alive) break;
          addValue(input.key, input.pad);
        }
      }
      if (!yielded || (kind === "shortest" && ended) || !alive) {
        state = "done";
        return done();
      }
      state = "suspended";
      return yieldValue(values);
    };

    const end = () => {
      if (state === "done") return done();
      if (state === "running") throw new TypeError("running zipper");
      state = state === "new" ? "done" : "running";
      const error = closeZipInputs(inputs);
      if (error) throw error;
      state = "done";
      return done();
    };

    // Zippers own their two detached-callable methods, which retain only this zipper's inputs.
    const result = { __proto__: helperPrototype, next: bind(next, undefined), return: bind(end, undefined) };
    defineProperty(result.next, "name", { value: "next" });
    defineProperty(result.return, "name", { value: "return" });
    return result;
  }

  method(Iterator, "concat", native("concat", 0, concat));
  method(Iterator, "from", native("from", 1, from));
  defineProperty(Iterator, "prototype", { value: prototype });
  method(Iterator, "zip", native("zip", 1, (iterables, options) => zipIterator(iterables, options, false)));
  method(Iterator, "zipKeyed", native("zipKeyed", 1, (iterables, options) => zipIterator(iterables, options, true)));

  const methods = {
    chunks(length) { return groups(this, length, false); },
    drop(limit) { return limited(this, limit, false); },
    filter(callback) { return mapped(this, callback, true); },
    flatMap,
    map(callback) { return mapped(this, callback, false); },
    take(limit) { return limited(this, limit, true); },
    windows(length, undersized) { return groups(this, length, true, undersized); },
    every(callback) { return consume(this, callback, "every"); },
    find(callback) { return consume(this, callback, "find"); },
    forEach(callback) { return consume(this, callback, "forEach"); },
    some(callback) { return consume(this, callback, "some"); },
    includes,
    join,
    reduce,
    toArray,
  };
  const names = ownKeys(methods);
  for (let index = 0; index < names.length; index++) {
    const name = names[index];
    method(prototype, name, native(name, name === "toArray" ? 0 : 1, methods[name]));
  }

  function accessor(key, names, get) {
    defineProperty(prototype, key, {
      get: native(names[0], 0, get),
      set: native(names[1], 1, function (value) {
        checkObject(this);
        if (this === prototype) throw new TypeError("Cannot assign to read only property");
        if (hasOwn(this, key)) this[key] = value;
        else defineProperty(this, key, { value, writable: true, configurable: true, enumerable: true });
      }),
      configurable: true,
    });
  }
  accessor("constructor", ["", ""], () => Iterator);
  method(prototype, dispose, iteratorDispose);
  method(prototype, iterator, native("[Symbol.iterator]", 0, function () { return this; }));
  accessor(tag, ["get [Symbol.toStringTag]", "set [Symbol.toStringTag]"], () => "Iterator");
  method(globalThis, "Iterator", Iterator);
})
