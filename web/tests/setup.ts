import '@testing-library/jest-dom/vitest'
import { configure } from '@testing-library/dom'

// Provider-level updates (auth bootstrap, stream resyncs) land after a test's
// awaited renders by design, and React prints the full act() explanation per
// occurrence, drowning every run in repeats. Drop that one warning; every
// other console error still surfaces.
const consoleError = console.error
console.error = (...args: unknown[]) => {
  const first = args[0]
  if (typeof first === 'string' && first.includes('not wrapped in act')) {
    return
  }
  consoleError(...args)
}

// CI workers stall for whole seconds under fork and GC pressure; the 1s
// default once failed a visibility-triggered roster swap mid-test. Every
// findBy* and waitFor shares this budget, so raise it here rather than
// copying per-assertion timeouts around the suite.
configure({ asyncUtilTimeout: 3_000 })

// jsdom ships neither observer; the transcript's autoscroll and shiki's
// container queries would throw on mount without a stand-in.
class ResizeObserverStub {
  observe() {}
  unobserve() {}
  disconnect() {}
}
if (typeof globalThis.ResizeObserver === 'undefined') {
  globalThis.ResizeObserver = ResizeObserverStub as unknown as typeof ResizeObserver
}

// Layout geometry for the virtualized transcript: jsdom reports every box at
// zero, which would render an empty window. A fixed viewport with uniform row
// heights keeps the window math deterministic; tests scroll by setting
// scrollTop and dispatching a scroll event.
if (typeof window !== 'undefined') {
  Object.defineProperty(HTMLElement.prototype, 'clientHeight', {
    configurable: true,
    get() {
      return 1200
    },
  })
  Object.defineProperty(HTMLElement.prototype, 'offsetHeight', {
    configurable: true,
    get() {
      return 72
    },
  })
  // jsdom ships no implementation; the queue cursor only keeps rows in view.
  Element.prototype.scrollIntoView = () => {}

  // jsdom reports every box at zero; a fixed in-viewport rect keeps geometry
  // checks (armed confirms, popover anchoring) deterministic. Tests that care
  // about placement spy per element.
  Element.prototype.getBoundingClientRect = function (this: Element) {
    return new DOMRect(0, 0, 1200, 72)
  }

  // jsdom ships no matchMedia either; components must not special-case that.
  window.matchMedia = (query: string): MediaQueryList =>
    ({
      matches: false,
      media: query,
      onchange: null,
      addEventListener() {},
      removeEventListener() {},
      addListener() {},
      removeListener() {},
      dispatchEvent: () => false,
    }) as MediaQueryList
}
