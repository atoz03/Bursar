// English mode rewrites Chinese text nodes and text attributes in place. Each rewrite
// remembers the source text and what was shown; when the app later changes the node,
// its new text becomes the source. Switching back restores only nodes that still show
// our text, then stops observing, so Chinese mode runs no translation at all.

type Translate = (text: string) => string;
type Shown = { source: string; shown: string };

const ATTRIBUTES = ["title", "placeholder", "aria-label", "alt"];
const KEEP_TEXT = 'script, style, code, pre, textarea, [contenteditable=""], [contenteditable="true"]';
// Ideographs, CJK punctuation and full-width forms.
const CHINESE = /[\u3000-\u303f\u3400-\u9fff\uff00-\uffef]/u;
const OBSERVE: MutationObserverInit = {
  childList: true,
  subtree: true,
  characterData: true,
  attributes: true,
  attributeFilter: ATTRIBUTES,
};

export type DomTranslatorOptions = {
  root: Element;
  // Elements left untouched, with everything inside them.
  skip: string;
  load: () => Promise<Translate>;
};

export function createDomTranslator(options: DomTranslatorOptions) {
  let english = false;
  let translate: Translate | null = null;
  let loading: Promise<void> | null = null;
  let observing = false;
  let queued = false;
  let texts = new WeakMap<Text, Shown>();
  let attributes = new WeakMap<Element, Map<string, Shown>>();
  const pendingTrees = new Set<Node>();
  const pendingAttributes = new Set<Element>();
  const observer = new MutationObserver((records) => {
    collect(records);
    queue();
  });

  function collect(records: MutationRecord[]) {
    for (const record of records) {
      if (record.type === "childList") record.addedNodes.forEach((node) => pendingTrees.add(node));
      else if (record.type === "attributes") pendingAttributes.add(record.target as Element);
      else pendingTrees.add(record.target);
    }
  }

  function queue() {
    if (queued) return;
    queued = true;
    queueMicrotask(flush);
  }

  function visitText(node: Text) {
    const seen = texts.get(node);
    if (english && translate) {
      const source = seen && node.data === seen.shown ? seen.source : node.data;
      const shown = CHINESE.test(source) ? translate(source) : source;
      if (shown === source) {
        texts.delete(node);
        return;
      }
      if (node.data !== shown) node.data = shown;
      texts.set(node, { source, shown });
    } else if (seen) {
      if (node.data === seen.shown) node.data = seen.source;
      texts.delete(node);
    }
  }

  function visitAttributes(element: Element) {
    if (!element.hasAttributes() && !attributes.has(element)) return;
    let seen = attributes.get(element);
    for (const name of ATTRIBUTES) {
      const value = element.getAttribute(name);
      const record = seen?.get(name);
      if (value === null) {
        seen?.delete(name);
      } else if (english && translate) {
        const source = record && value === record.shown ? record.source : value;
        const shown = CHINESE.test(source) ? translate(source) : source;
        if (shown === source) {
          seen?.delete(name);
          continue;
        }
        if (value !== shown) element.setAttribute(name, shown);
        if (!seen) attributes.set(element, (seen = new Map()));
        seen.set(name, { source, shown });
      } else if (record) {
        if (value === record.shown) element.setAttribute(name, record.source);
        seen?.delete(name);
      }
    }
  }

  function visit(node: Node, keepText: boolean) {
    if (node.nodeType === Node.TEXT_NODE) {
      if (!keepText) visitText(node as Text);
      return;
    }
    if (node.nodeType !== Node.ELEMENT_NODE) return;
    const element = node as Element;
    if (element.matches(options.skip)) return;
    visitAttributes(element);
    const keepChildren = keepText || element.matches(KEEP_TEXT);
    for (let child = element.firstChild; child; child = child.nextSibling) visit(child, keepChildren);
  }

  function visitTree(node: Node) {
    if (!node.isConnected) return;
    const parent = node.parentElement;
    if (parent?.closest(options.skip)) return;
    visit(node, Boolean(parent?.closest(KEEP_TEXT)));
  }

  function flush() {
    queued = false;
    if (!translate) return;
    collect(observer.takeRecords());
    const trees = Array.from(pendingTrees);
    const elements = Array.from(pendingAttributes);
    pendingTrees.clear();
    pendingAttributes.clear();
    for (const node of trees) visitTree(node);
    for (const element of elements) {
      if (element.isConnected && !element.closest(options.skip)) visitAttributes(element);
    }
    // Records left now come from the writes above.
    observer.takeRecords();
    if (!english) {
      observer.disconnect();
      observing = false;
      texts = new WeakMap();
      attributes = new WeakMap();
    }
  }

  function refresh() {
    if (!translate) return;
    if (english && !observing) {
      observer.observe(options.root, OBSERVE);
      observing = true;
    }
    if (!observing) return;
    pendingTrees.add(options.root);
    queue();
  }

  function setEnglish(value: boolean) {
    english = value;
    if (english && !translate) {
      loading ??= options.load().then(
        (loaded) => {
          translate = loaded;
        },
        (error) => {
          loading = null;
          console.error("English UI text failed to load", error);
        },
      );
      void loading.then(refresh);
      return;
    }
    refresh();
  }

  function stop() {
    observer.disconnect();
    observing = false;
    pendingTrees.clear();
    pendingAttributes.clear();
  }

  return { setEnglish, stop };
}
