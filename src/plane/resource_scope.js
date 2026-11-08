const $__ada_resource_scope = (() => {
  "use strict";
  const apply = Reflect.apply;
  const dispose = Symbol.dispose;
  const asyncDispose = Symbol.asyncDispose;
  const Type = TypeError;
  const Suppressed = SuppressedError;

  function register(scope, index, value) {
    if (value === undefined || value === null) return value;
    if (typeof value !== "object" && typeof value !== "function") throw new Type("not an object");
    const asynchronous = scope[index][0];
    let method = asynchronous ? value[asyncDispose] : undefined;
    const fallback = method === undefined || method === null;
    if (fallback) method = value[dispose];
    if (method === undefined || method === null) throw new Type("value is not disposable");
    if (typeof method !== "function") throw new Type("dispose method is not a function");
    scope[index] = [asynchronous, method, value, asynchronous && fallback];
    return value;
  }

  function disposeOne(entry) {
    const method = entry[1];
    if (method === undefined) return;
    const result = apply(method, entry[2], []);
    if (!entry[3]) return result;
  }

  return Object.freeze({
    register,
    disposeOne,
    suppress: (error, previous) => new Suppressed(error, previous),
  });
})();
