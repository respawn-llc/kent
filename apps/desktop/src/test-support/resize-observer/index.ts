export type ResizeObserverGeometry = Readonly<{
  clientHeight?: number | undefined;
  rect?: DOMRect | undefined;
  scrollHeight?: number | undefined;
}>;

export type ResizeObserverGeometryHarness = Readonly<{
  notify(): void;
  restore(): void;
  setGeometry(element: HTMLElement, geometry: ResizeObserverGeometry): void;
}>;

export function installHTMLElementOffsetHeight(getHeight: (this: HTMLElement) => number) {
  const originalOffsetHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
  Object.defineProperty(HTMLElement.prototype, "offsetHeight", {
    configurable: true,
    get: getHeight,
  });
  return {
    restore() {
      restoreDescriptor(HTMLElement.prototype, "offsetHeight", originalOffsetHeight);
    },
  };
}

export function installAnimatedHeightGeometry(initialHeight: number, scale = 1) {
  const observer = installResizeObserverGeometry();
  const originalOffsetHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
  const originalOffsetWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetWidth");
  let naturalHeight = initialHeight;
  let naturalWidth = 320;
  // Happy DOM has no layout. Resolve the rendered height through actual Motion
  // output while supplying the natural content height at the leaf nodes.
  const height = (element: HTMLElement): number => {
    if (element.style.height.endsWith("px")) return Number.parseFloat(element.style.height);
    return element.children.length === 0
      ? naturalHeight
      : Math.max(
          ...Array.from(element.children, (child) =>
            child instanceof HTMLElement ? height(child) : naturalHeight,
          ),
        );
  };
  Object.defineProperty(HTMLElement.prototype, "getBoundingClientRect", {
    configurable: true,
    value(this: HTMLElement) {
      return new DOMRect(0, 0, naturalWidth, height(this) * scale);
    },
  });
  Object.defineProperty(HTMLElement.prototype, "offsetHeight", {
    configurable: true,
    get(this: HTMLElement) {
      return height(this);
    },
  });
  Object.defineProperty(HTMLElement.prototype, "offsetWidth", {
    configurable: true,
    get: () => naturalWidth,
  });
  return {
    resize(nextHeight: number, nextWidth = naturalWidth) {
      naturalHeight = nextHeight;
      naturalWidth = nextWidth;
      observer.notify();
    },
    restore() {
      observer.restore();
      restoreDescriptor(HTMLElement.prototype, "offsetHeight", originalOffsetHeight);
      restoreDescriptor(HTMLElement.prototype, "offsetWidth", originalOffsetWidth);
    },
  };
}

export function installVirtualizedScrollGeometry(
  viewportHeight: number,
  measureObservedHeight?: (element: HTMLElement) => number | undefined,
): Readonly<{
  resize(element: HTMLElement, height: number): void;
  restore(): void;
}> {
  const originalResizeObserver = globalThis.ResizeObserver;
  const observers = new Set<TestResizeObserver>();
  class TestResizeObserver extends ControlledResizeObserver {
    constructor(callback: ResizeObserverCallback) {
      super(callback);
      observers.add(this);
    }
    override observe(target: Element) {
      super.observe(target);
      if (measureObservedHeight === undefined || !(target instanceof HTMLElement)) return;
      // The virtualizer can defer measuring new rows until the observer delivers a size.
      requestAnimationFrame(() => {
        if (!this.targets.has(target) || !target.isConnected) return;
        const height = measureObservedHeight(target);
        if (height !== undefined) this.resize(target, height);
      });
    }
    resize(target: HTMLElement, height: number) {
      if (!this.targets.has(target)) return;
      const box = [{ inlineSize: 800, blockSize: height }];
      this.notify([
        {
          target,
          borderBoxSize: box,
          contentBoxSize: box,
          devicePixelContentBoxSize: box,
          contentRect: new DOMRect(0, 0, 800, height),
        },
      ]);
    }
  }
  globalThis.ResizeObserver = TestResizeObserver;
  const clientHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "clientHeight");
  const scrollHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollHeight");
  const scrollTo = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollTo");
  const scrollTop = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollTop");
  const offsets = new WeakMap<HTMLElement, number>();
  Object.defineProperties(HTMLElement.prototype, {
    clientHeight: {
      configurable: true,
      get: () => viewportHeight,
    },
    scrollHeight: {
      configurable: true,
      get(this: HTMLElement) {
        // The list's size container supplies geometry that Happy DOM cannot lay out.
        const content = this.firstElementChild;
        return content instanceof HTMLElement ? Number.parseFloat(content.style.height) || 0 : 0;
      },
    },
    scrollTo: {
      configurable: true,
      value(this: HTMLElement, options: ScrollToOptions) {
        // Smooth scrolling has not reached its destination in the opening frame.
        if (options.behavior === "smooth") return;
        this.scrollTop = options.top ?? this.scrollTop;
        requestAnimationFrame(() => this.dispatchEvent(new Event("scroll")));
      },
    },
    scrollTop: {
      configurable: true,
      get(this: HTMLElement) {
        const offset = Math.max(0, Math.min(offsets.get(this) ?? 0, this.scrollHeight - this.clientHeight));
        offsets.set(this, offset);
        return offset;
      },
      set(this: HTMLElement, offset: number) {
        offsets.set(this, Math.max(0, Math.min(offset, this.scrollHeight - this.clientHeight)));
      },
    },
  });
  return {
    resize(element, height) {
      if (element.getAttribute("role") === "list") viewportHeight = height;
      for (const observer of observers) {
        observer.resize(element, height);
      }
    },
    restore() {
      globalThis.ResizeObserver = originalResizeObserver;
      restoreDescriptor(HTMLElement.prototype, "clientHeight", clientHeight);
      restoreDescriptor(HTMLElement.prototype, "scrollHeight", scrollHeight);
      restoreDescriptor(HTMLElement.prototype, "scrollTo", scrollTo);
      restoreDescriptor(HTMLElement.prototype, "scrollTop", scrollTop);
    },
  };
}

export function installResizeObserverGeometry(): ResizeObserverGeometryHarness {
  const originalResizeObserver = globalThis.ResizeObserver;
  const originalClientHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "clientHeight");
  const originalScrollHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "scrollHeight");
  const originalGetBoundingClientRect = Object.getOwnPropertyDescriptor(
    HTMLElement.prototype,
    "getBoundingClientRect",
  );
  const geometries = new WeakMap<HTMLElement, ResizeObserverGeometry>();
  const observers: ControlledResizeObserver[] = [];

  globalThis.ResizeObserver = class extends ControlledResizeObserver {
    constructor(callback: ResizeObserverCallback) {
      super(callback);
      observers.push(this);
    }
  };
  Object.defineProperty(HTMLElement.prototype, "clientHeight", {
    configurable: true,
    get(this: HTMLElement) {
      return geometries.get(this)?.clientHeight ?? 0;
    },
  });
  Object.defineProperty(HTMLElement.prototype, "scrollHeight", {
    configurable: true,
    get(this: HTMLElement) {
      return geometries.get(this)?.scrollHeight ?? 0;
    },
  });
  Object.defineProperty(HTMLElement.prototype, "getBoundingClientRect", {
    configurable: true,
    value(this: HTMLElement): DOMRect {
      const geometry = geometries.get(this);
      if (geometry?.rect !== undefined) {
        return geometry.rect;
      }
      return emptyRect();
    },
  });

  return {
    notify() {
      for (const observer of observers) {
        observer.notify();
      }
    },
    restore() {
      globalThis.ResizeObserver = originalResizeObserver;
      restoreDescriptor(HTMLElement.prototype, "clientHeight", originalClientHeight);
      restoreDescriptor(HTMLElement.prototype, "scrollHeight", originalScrollHeight);
      restoreDescriptor(HTMLElement.prototype, "getBoundingClientRect", originalGetBoundingClientRect);
    },
    setGeometry(element, geometry) {
      geometries.set(element, geometry);
    },
  };
}

class ControlledResizeObserver implements ResizeObserver {
  readonly #callback: ResizeObserverCallback;
  protected readonly targets = new Set<Element>();

  constructor(callback: ResizeObserverCallback) {
    this.#callback = callback;
  }

  disconnect(): void {
    this.targets.clear();
  }

  observe(target: Element): void {
    this.targets.add(target);
  }

  unobserve(target: Element): void {
    this.targets.delete(target);
  }

  notify(entries: ResizeObserverEntry[] = []): void {
    this.#callback(entries, this);
  }
}

function restoreDescriptor(
  prototype: typeof HTMLElement.prototype,
  property:
    | "clientHeight"
    | "getBoundingClientRect"
    | "offsetHeight"
    | "offsetWidth"
    | "scrollHeight"
    | "scrollTo"
    | "scrollTop",
  descriptor: PropertyDescriptor | undefined,
): void {
  if (descriptor === undefined) {
    Reflect.deleteProperty(prototype, property);
  } else {
    Object.defineProperty(prototype, property, descriptor);
  }
}

function emptyRect(): DOMRect {
  return {
    bottom: 0,
    height: 0,
    left: 0,
    right: 0,
    top: 0,
    width: 0,
    x: 0,
    y: 0,
    toJSON: () => ({}),
  };
}
