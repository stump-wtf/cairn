// Unit tests for the select-text-to-comment toolbar in markdown.js and
// code.js. Both viewers float a "💬 Comment" button over a prose/code
// selection. Two bugs made it useless:
//
//   1. Clicking it did nothing: the default mousedown collapsed the selection
//      before `click` fired, so the composer was never armed. Fixed with a
//      preventDefault on the button's mousedown.
//   2. Deselecting the text left the button on screen: dismissal only ran on
//      mouseup and Shift-keyup. Fixed with a document mousedown listener that
//      clears the toolbar for any press outside it (and must NOT clear it for
//      a press on its own button, or bug 1 comes back).
//
// These run under plain node against a minimal fake DOM: the modules are
// loaded with readyState 'loading' so init() never runs, and the exported
// selection handlers are driven directly. The same scenario matrix runs
// against both viewers so the two copies cannot drift.
'use strict';

var assert = require('assert');

// ---- minimal fake DOM ------------------------------------------------------

var doc;

function textNode(value) {
  return { nodeType: 3, nodeValue: value, parentNode: null,
    get textContent() { return this.nodeValue; } };
}

// matches supports the selectors the two scripts use: `.class`, `#id`, `tag`,
// `tag[name="v"]` and `[attr]`.
function matches(e, sel) {
  if (!e || e.nodeType !== 1) return false;
  if (sel[0] === '.') return e.className.split(/\s+/).indexOf(sel.slice(1)) !== -1;
  if (sel[0] === '#') return e.id === sel.slice(1);
  var attr = sel.match(/^\[([\w-]+)\]$/);
  if (attr) return Object.prototype.hasOwnProperty.call(e.attrs, attr[1]);
  var tagged = sel.match(/^(\w+)(?:\[name="([^"]*)"\])?$/);
  if (!tagged) return false;
  if (tagged[1].toUpperCase() !== e.tagName) return false;
  return !tagged[2] || e.name === tagged[2];
}

function el(tag, cls) {
  var e = { nodeType: 1, tagName: tag.toUpperCase(), className: cls || '', childNodes: [],
    parentNode: null, attrs: {}, style: {}, listeners: {}, value: '', id: '', name: '',
    textContent: '' };
  Object.defineProperty(e, 'firstChild', { get: function () { return e.childNodes[0] || null; } });
  e.appendChild = function (c) { c.parentNode = e; e.childNodes.push(c); return c; };
  e.insertBefore = function (c, ref) {
    c.parentNode = e;
    var i = ref ? e.childNodes.indexOf(ref) : -1;
    if (i < 0) e.childNodes.push(c); else e.childNodes.splice(i, 0, c);
    return c;
  };
  e.removeChild = function (c) {
    var i = e.childNodes.indexOf(c);
    if (i >= 0) e.childNodes.splice(i, 1);
    c.parentNode = null;
    return c;
  };
  e.remove = function () { if (e.parentNode) e.parentNode.removeChild(e); };
  e.contains = function (n) { for (var c = n; c; c = c.parentNode) { if (c === e) return true; } return false; };
  e.closest = function (sel) { for (var c = e; c; c = c.parentNode) { if (matches(c, sel)) return c; } return null; };
  e.setAttribute = function (k, v) { e.attrs[k] = v; };
  e.getAttribute = function (k) { return e.attrs[k]; };
  e.addEventListener = function (type, fn) { (e.listeners[type] = e.listeners[type] || []).push(fn); };
  // dispatch runs the listeners attached with addEventListener and then
  // BUBBLES to each ancestor and the document, the way a real mouse event
  // does, so a document-level listener sees a press on a nested button.
  // preventDefault is reported through ev.defaultPrevented.
  e.dispatch = function (type) {
    var ev = { type: type, target: e, defaultPrevented: false,
      preventDefault: function () { this.defaultPrevented = true; } };
    for (var n = e; n; n = n.parentNode) {
      (n.listeners[type] || []).forEach(function (fn) { fn.call(n, ev); });
    }
    (d().listeners[type] || []).forEach(function (fn) { fn.call(d(), ev); });
    return ev;
  };
  e.focus = function () { doc.activeElement = e; };
  e.querySelectorAll = function (sel) {
    var out = [];
    (function walk(n) {
      n.childNodes.forEach(function (c) {
        if (c.nodeType === 1) { if (matches(c, sel)) out.push(c); walk(c); }
      });
    })(e);
    return out;
  };
  e.querySelector = function (sel) { return e.querySelectorAll(sel)[0] || null; };
  return e;
}

function textNodesOf(n, out) {
  n.childNodes.forEach(function (c) {
    if (c.nodeType === 3) out.push(c); else textNodesOf(c, out);
  });
  return out;
}

function makeDocument() {
  var d = {
    readyState: 'loading', activeElement: null, listeners: {},
    addEventListener: function (type, fn) {
      (d.listeners[type] = d.listeners[type] || []).push(fn);
    },
    createElement: function (tag) { return el(tag, ''); },
    createTextNode: function (s) { return textNode(s); },
    getElementById: function (id) {
      var found = null;
      (function walk(n) {
        n.childNodes.forEach(function (c) { if (c.nodeType === 1) { if (c.id === id) found = c; walk(c); } });
      })(d.body);
      return found;
    },
    querySelector: function (sel) { return d.body.querySelector(sel); },
    querySelectorAll: function (sel) { return d.body.querySelectorAll(sel); },
    // createTreeWalker yields the text nodes under root in document order,
    // honouring a filter's FILTER_REJECT (used to skip injected controls).
    createTreeWalker: function (root, what, filter) {
      var nodes = textNodesOf(root, []).slice(), i = -1;
      return { nextNode: function () {
        while (++i < nodes.length) {
          if (filter && filter.acceptNode(nodes[i]) === 2) continue;
          return nodes[i];
        }
        return null;
      } };
    }
  };
  d.body = el('body', '');
  return d;
}

// d() is the current document, for bubbling an event past the body.
function d() { return doc; }

global.NodeFilter = { SHOW_TEXT: 4, FILTER_ACCEPT: 1, FILTER_REJECT: 2 };
var selection = null;
global.window = {
  addEventListener: function () {},
  location: { pathname: '/RhGHlvCZ', hash: '' },
  scrollX: 0, scrollY: 0,
  getSelection: function () { return selection; }
};

// resetDocument installs a fresh page. With an api it also registers the
// document mousedown listener exactly as the viewer's init() does, so a
// press on the toolbar's button bubbles up to the dismissal rule.
function resetDocument(api) {
  doc = makeDocument();
  global.document = doc;
  if (api) doc.addEventListener('mousedown', api.onDocumentMouseDown);
}

// installComposer builds the shell's comment form; omit it to model a
// signed-out reader (the shell renders no composer at all).
function installComposer() {
  var form = el('form', 'comment-composer');
  var textarea = el('textarea', '');
  textarea.id = 'comment-body';
  form.appendChild(textarea);
  doc.body.appendChild(form);
  return { form: form, textarea: textarea };
}

// select installs a selection over `node` and returns its range, so a test
// can tweak it (collapse it, blank its text, move it off the viewer).
function select(node, startOffset, text, ancestor) {
  var range = { startContainer: node, startOffset: startOffset, endContainer: node,
    endOffset: startOffset + text.length, commonAncestorContainer: ancestor || node,
    getBoundingClientRect: function () { return { top: 120, left: 40 }; } };
  selection = { isCollapsed: false, rangeCount: 1, getRangeAt: function () { return range; },
    toString: function () { return text; } };
  return range;
}

resetDocument();
var md = require('../assets/markdown.js');
var code = require('../assets/code.js');

// ---- pages -----------------------------------------------------------------

// markdownPage mirrors the markdown viewer: `.md-prose` holding a paragraph.
function markdownPage() {
  var prose = el('div', 'md-prose');
  var p = el('p', '');
  var t = textNode('The quick brown fox');
  p.appendChild(t);
  prose.appendChild(p);
  doc.body.appendChild(prose);
  return { container: prose, text: t, start: 4, quote: 'quick' };
}

// codePage mirrors the code viewer: `[data-code-table]` with one `.code-row`
// whose `.code-line-code` span holds the source line.
function codePage() {
  var table = el('table', 'code-table');
  table.setAttribute('data-code-table', '');
  var row = el('tr', 'code-row');
  var cell = el('td', 'code-line-cell');
  var span = el('span', 'code-line-code');
  var t = textNode('alpha beta gamma');
  span.appendChild(t);
  cell.appendChild(span);
  row.appendChild(cell);
  table.appendChild(row);
  doc.body.appendChild(table);
  return { container: table, text: t, start: 0, quote: 'alpha' };
}

// ---- scenarios -------------------------------------------------------------

var VIEWERS = [
  { name: 'markdown', api: md, toolbar: 'md-sel-toolbar', chip: 'md-sel-chip', page: markdownPage },
  { name: 'code', api: code, toolbar: 'code-sel-toolbar', chip: 'code-line-chip', page: codePage }
];

VIEWERS.forEach(function (v) {
  var api = v.api;

  function open() {
    resetDocument(api);
    var page = v.page();
    var composer = installComposer();
    select(page.text, page.start, page.quote);
    api.onSelection();
    return { page: page, composer: composer };
  }

  // HAPPY: select text -> the toolbar appears with a labelled button.
  (function () {
    var s = open();
    assert.strictEqual(api.hasSelToolbar(), true, v.name + ': toolbar appears over a selection');
    var bar = doc.body.querySelector('.' + v.toolbar);
    var btn = bar.querySelector('button');
    assert.strictEqual(btn.getAttribute('aria-label'), 'Comment on the selected text', v.name + ': button is labelled');
    assert.ok(bar.style.top && bar.style.left, v.name + ': toolbar is positioned over the selection');
  })();

  // HAPPY: pressing the button keeps the selection and the toolbar alive, and
  // the click arms the composer with the selection anchor (bug 1).
  (function () {
    var s = open();
    var btn = doc.body.querySelector('.' + v.toolbar).querySelector('button');
    var ev = btn.dispatch('mousedown');
    assert.strictEqual(ev.defaultPrevented, true, v.name + ': mousedown on the button is preventDefault-ed');
    assert.strictEqual(api.hasSelToolbar(), true, v.name + ': toolbar survives the press on its own button');
    btn.dispatch('click');
    var form = s.composer.form;
    var start = form.querySelector('input[name="sel_start"]');
    var end = form.querySelector('input[name="sel_end"]');
    var quote = form.querySelector('input[name="quote"]');
    assert.ok(start && end && quote, v.name + ': click creates the hidden anchor inputs');
    assert.deepStrictEqual([start.value, end.value, quote.value],
      [String(s.page.start), String(s.page.start + s.page.quote.length), s.page.quote],
      v.name + ': click arms the composer with start/end/quote');
    var chip = doc.getElementById(v.chip);
    assert.ok(chip && chip.textContent.indexOf(s.page.quote) !== -1, v.name + ': the composer chip names the quote');
    assert.strictEqual(doc.activeElement, s.composer.textarea, v.name + ': the comment textarea is focused');
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': toolbar is dismissed after the click');
  })();

  // HAPPY: a press anywhere else dismisses the toolbar (bug 2).
  (function () {
    var s = open();
    api.onDocumentMouseDown({ target: s.page.container });
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': a press on the viewer dismisses the toolbar');

    var again = open();
    api.onDocumentMouseDown({ target: again.composer.form });
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': a press on the composer dismisses the toolbar');
  })();

  // HAPPY: a second selection replaces the toolbar rather than stacking.
  (function () {
    var s = open();
    select(s.page.text, s.page.start + 10, 'brown');
    api.onSelection();
    var bars = doc.body.querySelectorAll('.' + v.toolbar);
    assert.strictEqual(bars.length, 1, v.name + ': re-selecting leaves exactly one toolbar');
    bars[0].querySelector('button').dispatch('mousedown');
    bars[0].querySelector('button').dispatch('click');
    var quote = s.composer.form.querySelector('input[name="quote"]');
    assert.strictEqual(quote.value, 'brown', v.name + ': the second selection is the one captured');
  })();

  // UNHAPPY: a collapsed selection clears the toolbar.
  (function () {
    var s = open();
    assert.strictEqual(api.hasSelToolbar(), true, v.name + ': precondition, toolbar is up');
    selection.isCollapsed = true;
    api.onSelection();
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': a collapsed selection clears the toolbar');
  })();

  // UNHAPPY: no selection at all (rangeCount 0) clears it without throwing.
  (function () {
    open();
    selection.rangeCount = 0;
    api.onSelection();
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': an empty selection clears the toolbar');
  })();

  // UNHAPPY: a selection outside the viewer never raises the toolbar.
  (function () {
    var s = open();
    api.onDocumentMouseDown({ target: s.page.container });
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': precondition, toolbar is down');
    select(s.composer.textarea, 0, 'elsewhere');
    api.onSelection();
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': a selection outside the viewer raises no toolbar');
  })();

  // UNHAPPY: a whitespace-only selection raises no toolbar.
  (function () {
    var s = open();
    api.onDocumentMouseDown({ target: s.page.container });
    select(s.page.text, 3, '   ');
    api.onSelection();
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': a whitespace-only selection raises no toolbar');
  })();

  // UNHAPPY: a page with no viewer never raises a toolbar.
  (function () {
    resetDocument(api);
    installComposer();
    var stray = el('p', '');
    var t = textNode('nothing to anchor here');
    stray.appendChild(t);
    doc.body.appendChild(stray);
    select(t, 0, 'nothing');
    api.onSelection();
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': no viewer on the page means no toolbar');
  })();

  // UNHAPPY: a signed-out reader has no composer, so the click dismisses the
  // toolbar and arms nothing, without throwing.
  (function () {
    resetDocument(api);
    var page = v.page();
    select(page.text, page.start, page.quote);
    api.onSelection();
    var btn = doc.body.querySelector('.' + v.toolbar).querySelector('button');
    btn.dispatch('mousedown');
    btn.dispatch('click');
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': without a composer the click just dismisses the toolbar');
    assert.strictEqual(doc.body.querySelector('.comment-composer'), null, v.name + ': no composer is invented');
  })();

  // UNHAPPY: the dismiss listener is a no-op when there is nothing to dismiss,
  // and tolerates a target with no closest() (a text node, or the window).
  (function () {
    var s = open();
    api.onDocumentMouseDown({ target: s.page.container });
    assert.doesNotThrow(function () { api.onDocumentMouseDown({ target: null }); }, v.name + ': no toolbar, null target');
    assert.doesNotThrow(function () { api.onDocumentMouseDown({ target: {} }); }, v.name + ': no toolbar, target without closest');
  })();

  // UNHAPPY: another viewer's toolbar does not count as this one's, so a page
  // carrying both never keeps a stale bar alive.
  (function () {
    var s = open();
    var foreign = el('div', v.toolbar === 'md-sel-toolbar' ? 'code-sel-toolbar' : 'md-sel-toolbar');
    var btn = el('button', '');
    foreign.appendChild(btn);
    doc.body.appendChild(foreign);
    api.onDocumentMouseDown({ target: btn });
    assert.strictEqual(api.hasSelToolbar(), false, v.name + ': a press on the other viewer toolbar dismisses this one');
    assert.ok(foreign.parentNode, v.name + ': the other toolbar is not touched');
  })();
});

// ---- pure predicate --------------------------------------------------------

[[md, 'md-sel-toolbar'], [code, 'code-sel-toolbar']].forEach(function (p) {
  var owns = p[0].toolbarOwnsTarget, cls = p[1];
  var inside = el('div', cls).appendChild(el('button', ''));
  assert.strictEqual(owns(inside, cls), true, 'toolbarOwnsTarget: a descendant of the toolbar is owned');
  assert.strictEqual(owns(el('p', 'md-block-body'), cls), false, 'toolbarOwnsTarget: unrelated content is not owned');
  assert.strictEqual(owns(null, cls), false, 'toolbarOwnsTarget: null target');
  assert.strictEqual(owns({}, cls), false, 'toolbarOwnsTarget: target without closest');
});

console.log('selection_toolbar_test.js: ok');
