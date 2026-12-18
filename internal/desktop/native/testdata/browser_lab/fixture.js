(() => {
  "use strict";

  const input = document.getElementById("input");
  const other = document.getElementById("other");
  const button = document.getElementById("button");
  const otherButton = document.getElementById("other-button");
  const vscroll = document.getElementById("vscroll");
  const hscroll = document.getElementById("hscroll");
  const readback = document.getElementById("readback");
  const eventLog = document.getElementById("event-log");

  const state = {
    buttonCount: 0,
    otherButtonCount: 0,
    wrongClickCount: 0,
    keyDown: 0,
    keyUp: 0,
    inputEvents: 0,
    wheelEvents: 0,
    vScrollEvents: 0,
    hScrollEvents: 0,
    events: [],
    lastPointer: null,
    lastWheel: null,
    cspViolations: [],
  };

  function sync() {
    readback.textContent = `button=${state.buttonCount} other=${state.otherButtonCount} wrong=${state.wrongClickCount}`;
    eventLog.textContent = JSON.stringify(state.events.slice(-12));
  }

  function record(type, detail) {
    state.events.push(Object.assign({ type }, detail || {}));
    if (state.events.length > 200) {
      state.events.shift();
    }
    sync();
  }

  button.addEventListener("click", (event) => {
    state.buttonCount += 1;
    record("button_click", { x: event.clientX, y: event.clientY, target: event.target.id });
  });
  otherButton.addEventListener("click", (event) => {
    state.otherButtonCount += 1;
    record("other_button_click", { x: event.clientX, y: event.clientY, target: event.target.id });
  });
  document.addEventListener("click", (event) => {
    if (event.target === otherButton) {
      state.wrongClickCount += 1;
      record("wrong_target_click", { x: event.clientX, y: event.clientY, target: event.target.id });
    }
  });
  document.addEventListener("keydown", (event) => {
    state.keyDown += 1;
    record("keydown", { key: event.key, code: event.code, ctrl: event.ctrlKey, alt: event.altKey, meta: event.metaKey });
  });
  document.addEventListener("keyup", (event) => {
    state.keyUp += 1;
    record("keyup", { key: event.key, code: event.code });
  });
  input.addEventListener("input", () => {
    state.inputEvents += 1;
    record("input", { valueLength: input.value.length });
  });
  input.addEventListener("focus", () => record("focus", { id: "input" }));
  other.addEventListener("focus", () => record("focus", { id: "other" }));
  document.addEventListener("mousemove", (event) => {
    state.lastPointer = {
      x: event.clientX,
      y: event.clientY,
      target: event.target && event.target.id ? event.target.id : "",
    };
  });
  document.addEventListener("wheel", (event) => {
    state.wheelEvents += 1;
    state.lastWheel = {
      dx: event.deltaX,
      dy: event.deltaY,
      x: event.clientX,
      y: event.clientY,
      target: event.target && event.target.id ? event.target.id : "",
    };
  }, { passive: true });
  vscroll.addEventListener("scroll", () => {
    state.vScrollEvents += 1;
  });
  hscroll.addEventListener("scroll", () => {
    state.hScrollEvents += 1;
  });
  document.addEventListener("securitypolicyviolation", (event) => {
    state.cspViolations.push({
      blockedURI: event.blockedURI,
      violatedDirective: event.violatedDirective,
    });
  });

  window.__fixture = {
    reset() {
      state.buttonCount = 0;
      state.otherButtonCount = 0;
      state.wrongClickCount = 0;
      state.keyDown = 0;
      state.keyUp = 0;
      state.inputEvents = 0;
      state.wheelEvents = 0;
      state.vScrollEvents = 0;
      state.hScrollEvents = 0;
      state.events = [];
      state.lastPointer = null;
      state.lastWheel = null;
      state.cspViolations = [];
      input.value = "";
      other.value = "";
      vscroll.scrollTop = 0;
      vscroll.scrollLeft = 0;
      hscroll.scrollTop = 0;
      hscroll.scrollLeft = 0;
      if (document.activeElement && typeof document.activeElement.blur === "function") {
        document.activeElement.blur();
      }
      sync();
      return true;
    },
    metrics() {
      return {
        innerWidth,
        innerHeight,
        outerWidth,
        outerHeight,
        screenX,
        screenY,
        devicePixelRatio,
        scrollX,
        scrollY,
        visualViewport: {
          width: visualViewport.width,
          height: visualViewport.height,
          scale: visualViewport.scale,
          offsetLeft: visualViewport.offsetLeft,
          offsetTop: visualViewport.offsetTop,
        },
      };
    },
    rect(id) {
      const element = document.getElementById(id);
      if (!element) {
        return null;
      }
      const rect = element.getBoundingClientRect();
      return {
        x: rect.x,
        y: rect.y,
        width: rect.width,
        height: rect.height,
        clientWidth: element.clientWidth,
        clientHeight: element.clientHeight,
        scrollWidth: element.scrollWidth,
        scrollHeight: element.scrollHeight,
      };
    },
    state() {
      return {
        buttonCount: state.buttonCount,
        otherButtonCount: state.otherButtonCount,
        wrongClickCount: state.wrongClickCount,
        keyDown: state.keyDown,
        keyUp: state.keyUp,
        inputEvents: state.inputEvents,
        wheelEvents: state.wheelEvents,
        vScrollEvents: state.vScrollEvents,
        hScrollEvents: state.hScrollEvents,
        inputValue: input.value,
        otherValue: other.value,
        activeId: document.activeElement ? document.activeElement.id : "",
        vscrollTop: vscroll.scrollTop,
        vscrollLeft: vscroll.scrollLeft,
        hscrollTop: hscroll.scrollTop,
        hscrollLeft: hscroll.scrollLeft,
        lastPointer: state.lastPointer,
        lastWheel: state.lastWheel,
        events: state.events.slice(-40),
        cspViolations: state.cspViolations.slice(),
        pageScrollX: scrollX,
        pageScrollY: scrollY,
      };
    },
    elementAt(x, y) {
      const element = document.elementFromPoint(x, y);
      return element ? { id: element.id, tag: element.tagName } : null;
    },
    focusId() {
      return document.activeElement ? document.activeElement.id : "";
    },
  };
  sync();
})();
