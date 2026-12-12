// Trajectory viewer behaviors (ADR-0011 "bespoke vanilla-JS/SVG widget"): the
// span waterfall geometry, the span↔stream cross-highlight, reaction/comment
// pickers, lazy span-output fetch, and the live SSE span stream. Plain vanilla
// JS — no eval, no inline expressions — so it runs under the shell's
// 'self'-only CSP (bar geometry is applied via CSSOM setters, which CSP
// style-src does not intercept, never via inline style attributes).
//
// Everything here is progressive enhancement: the server already rendered the
// waterfall rows, the full activity stream, the run stats, and the comment
// thread, so the page is complete and screen-reader operable with JS disabled.
(function () {
  'use strict';

  function csrf() {
    var m = document.cookie.match(/(?:^|;\s*)cairn_csrf=([^;]+)/);
    return m ? decodeURIComponent(m[1]) : '';
  }

  // ---- Waterfall geometry ------------------------------------------------
  // Size every bar by its DURATION against the run's longest span, and refresh
  // the timeline strip. Re-run after a live span append so a new longest span
  // re-proportions the whole waterfall. Returns the WALL time (still derived as
  // max(start+duration)), which the live stats refresh reports separately — the
  // bars no longer use it, but the run's elapsed figure is still real.
  // ZOOM is how many multiples of the visible track width the time axis is
  // stretched to. A flame graph only works if a TYPICAL span is wide enough to
  // see, so the stretch targets the MEDIAN work span at roughly 1/30 of the
  // viewport — not the p95. Anchoring on p95 under-zoomed any run with a few
  // long spans: a run of 6–13s spans plus two 560s turns computed zoom ≈ 1, so
  // everything after the long turns sat crushed against the right edge, which
  // is exactly the squish this exists to remove. The graph is deliberately NOT
  // bounded by the viewport on the right — it extends as far as legibility
  // needs and the scroll-driven pan walks along it. The cap is a DOM-sanity
  // backstop (a 300-viewport-wide track is ~300k px), not a design bound.
  function zoomFor(root) {
    var wall = collapsedWallMS(root), durs = [];
    root.querySelectorAll('.wf-bar').forEach(function (bar) {
      var d = num(bar.dataset.durMs);
      if (bar.dataset.cat !== 'prompt' && d > 0) durs.push(d);
    });
    if (!(wall > 0) || !durs.length) return 1;
    var s = durs.slice().sort(function (a, b) { return a - b; });
    var med = s[Math.floor(s.length / 2)];
    if (!(med > 0)) return 1;
    return Math.min(Math.max(wall / (med * 30), 1), 300);
  }

  // The working-time total the axis covers, sent by the server in ms.
  function collapsedWallMS(root) {
    var wf = root.querySelector('.waterfall');
    return wf ? Math.max(num(wf.dataset.collapsedWallMs), 1) : 1;
  }

  function layoutWaterfall(root) {
    var bars = root.querySelectorAll('.wf-bar');
    var rows = root.querySelector('[data-wf-rows]');
    var wall = 1, durs = [];
    bars.forEach(function (bar) {
      var end = num(bar.dataset.startMs) + num(bar.dataset.durMs);
      if (end > wall) wall = end;
      if (bar.dataset.cat !== 'prompt') durs.push(num(bar.dataset.durMs));
    });
    var zoom = zoomFor(root);
    var wallMS = collapsedWallMS(root);
    var longest = yardstick(durs);

    // The zoom is applied as a PERCENTAGE on the ROW, via one custom property
    // the stylesheet reads — not as pixel widths on 800 rows.
    //
    // It has to be the row, not just the track: a wide track inside a
    // viewport-width row leaves the row itself one screen wide, so panning
    // right scrolls past the end of every row and the pane goes blank. The row
    // is the thing that must be as wide as the zoomed axis, both so horizontal
    // scrolling keeps it in view and so the sticky label column has something
    // to stick to.
    //
    // Percentages rather than measured pixels because they need no layout read:
    // a pixel width computed from clientWidth is wrong whenever the pane has
    // not been laid out yet (hidden panel, pre-font-load, an offscreen render),
    // and silently collapses the whole graph to 1px when that happens.
    if (rows) rows.style.setProperty('--wf-zoom', (zoom * 100) + '%');

    bars.forEach(function (bar) {
      // A real flame graph again: LEFT is when the span started on the collapsed
      // working-time axis, WIDTH is how long it ran on that same axis. Both are
      // percentages of the zoomed track, so they stay correct at any zoom.
      // Percentages are computed HERE from exact milliseconds, never sent
      // pre-rounded: a 7s span on a 5000s axis is 0.14%, which one decimal place
      // truncates to zero — that flattened every bar in a long run.
      if (!bar.dataset.posMs) {   // no server geometry: fall back to duration-relative
        bar.style.left = '0%';
        bar.style.width = Math.max(clamp(num(bar.dataset.durMs) / longest * 100), 0.6) + '%';
        return;
      }
      bar.style.left = (num(bar.dataset.posMs) / wallMS * 100) + '%';
      if (bar.dataset.cat === 'prompt') {
        bar.style.width = '16px';   // a marker, never a length (see trajectory.css)
      } else {
        // The floor is in PIXELS of the zoomed track, so a sub-second span stays
        // visible and clickable without misreporting its length.
        bar.style.width = 'max(' + (num(bar.dataset.durMs) / wallMS * 100) + '%, 3px)';
      }
      var dur = bar.querySelector('.wf-dur');
      if (dur) { dur.style.right = 'auto'; dur.style.left = 'calc(100% + 6px)'; }
    });

    if (rows) syncPan(root);
    layoutTimeline(root);
    return wall;
  }

  // Vertical scroll drives horizontal pan: down walks forward through the run,
  // up walks back.
  //
  // The pan tracks a ROW's time, not the scroll fraction. The first version
  // mapped vertical fraction to horizontal fraction linearly, which assumes
  // row index is proportional to time — false for any real run, where a burst
  // of quick tool calls is row-dense but time-sparse and one long turn is the
  // reverse. Wherever the two diverged, the bars belonging to the visible rows
  // sat outside the visible time window and the pane looked empty.
  //
  // The anchor row walks the FULL row range as the pane scrolls — the top of
  // the list anchors the first row, the bottom the last, interpolating between
  // neighbours in between. The previous anchor was the centre VISIBLE row,
  // which by construction can never be a row in the first or last
  // half-viewport: with one dominant span near the top, scrollTop 0 therefore
  // still anchored the pan on that span's midpoint, and the opening bars sat
  // unreachably off-screen left no matter how far up the reader scrolled. At
  // mid-scroll this anchor coincides with the centre visible row, so the
  // span-you-are-looking-at-is-on-screen property survives everywhere the old
  // maths actually delivered it.
  //
  // The anchor is a MONOTONE time envelope over the rows (monotoneAnchors),
  // not the raw row midpoint: a depth-first waterfall emits a sub-agent parent
  // BEFORE its children, while the parent's midpoint sorts AFTER every child's
  // — so raw anchors briefly walk backwards inside every sub-agent. The
  // envelope keeps the row→time relation non-decreasing, which is what makes
  // the inverse lookup (scrollTopForTime) well-defined.
  function syncPan(root) {
    var rows = root.querySelector('[data-wf-rows]');
    if (!rows) return;
    var hMax = rows.scrollWidth - rows.clientWidth;
    if (hMax <= 0) return;
    var items = rows.children;
    if (!items.length) return;
    var vMax = rows.scrollHeight - rows.clientHeight;
    // The pin is the live-run invariant (keepPan): when the reader has parked
    // at the bottom of a still-streaming run, each appended span RE-ANCHORS
    // the pan to the newest row rather than letting the fractional row index
    // their scrollTop resolves to drift backwards as the list grows.
    var fi;
    if (rows._panPin && vMax > 0 && rows.scrollHeight - rows.clientHeight - rows.scrollTop <= 48) {
      fi = items.length - 1;
    } else {
      // Clamped because macOS rubber-banding reports scrollTop outside
      // [0, vMax] mid-bounce, which would index past the row array.
      fi = Math.min(Math.max((vMax > 0 ? rows.scrollTop / vMax : 0) * (items.length - 1), 0), items.length - 1);
    }
    var i0 = Math.floor(fi);
    var anchors = monotoneAnchors(items);
    // Walk to the nearest ANCHORED row rather than reading anchors[i0] flat:
    // live-appended rows carry no posMs (appendWaterfallRow has only the raw
    // SSE start, never the server's collapsed position), so on a streaming run
    // the last rows are all null — and those are exactly the rows _panPin aims
    // fi at. Reading flat made both t0 and t1 null there and syncPan returned
    // without panning, which silently turned the pin into a no-op (#61).
    var t0 = anchorAt(anchors, i0, -1);
    var t1 = anchorAt(anchors, Math.min(i0 + 1, items.length - 1), 1);
    if (t0 === null) t0 = t1;
    if (t1 === null) t1 = t0;
    if (t0 === null) return;
    var t = t0 + (t1 - t0) * (fi - i0);
    // Over the TRACK axis, not the whole row: `scrollWidth`/`clientWidth` here
    // put the forward map on a different scale from the box and the ruler
    // (trackViewport), so the thing the pan centred and the thing the box
    // claimed were on screen drifted apart by a label column (#61).
    var ax = trackAxis(rows);
    var target = timeToScrollLeft(t, collapsedWallMS(root), ax.axisW, ax.viewW);
    rows.scrollLeft = Math.min(Math.max(target, 0), hMax);
    layoutRuler(root);
  }

  // The nearest anchored row from `i` walking in `step`, over the monotone
  // envelope. An unanchored row (see anchorTime) pins the pan to its closest
  // real neighbour instead of cancelling the pan.
  function anchorAt(anchors, i, step) {
    for (var j = i; j >= 0 && j < anchors.length; j += step) {
      if (anchors[j] !== null && anchors[j] !== undefined) return anchors[j];
    }
    return null;
  }

  // A row's time on the collapsed axis: its span's START (posMs), the point in
  // the run the row marks in reading order.
  //
  // Two earlier anchors were wrong in opposite directions. Midpoint
  // (posMs + dur/2) aimed the pan at a span's optical centre, but a sub-agent
  // parent outlasts its children, so its midpoint sorted AFTER theirs while
  // the depth-first walk emits its row BEFORE them — the raw anchor sequence
  // walked time backward inside every sub-agent, and the first-crossing
  // inverse (scrollTopForTime) collapsed the whole excursion onto one row
  // step. Clamping that sequence monotone with a carry-forward-max only moved
  // the collapse to the forward direction: scrolling through the sub-agent
  // froze the pan until the last row.
  //
  // A start anchor sorts a parent BEFORE its children, which is where its row
  // actually sits, so the raw sequence is monotone for the nesting case and
  // the envelope below only has to resolve genuine time OVERLAPS (a span whose
  // start precedes an already-emitted deeper row), which it resolves in
  // reading order — the right answer for a reading-order-driven pan.
  //
  // No posMs means no place on the collapsed axis at all, so the row has no
  // anchor rather than an anchor of zero. Live-appended rows are exactly this
  // case — appendWaterfallRow has only the span's raw start/duration from the
  // SSE payload, never the server's collapsed position, which is why
  // layoutWaterfall carries its own !posMs fallback. Reading the absent value
  // as 0 anchored every streamed row at the START of the run, and since the
  // bottom of the pane now anchors the LAST row, scrolling down to watch spans
  // arrive threw the pan back to 0.0s on the first appended span.
  function anchorTime(item) {
    var bar = item.querySelector('.wf-bar');
    if (!bar || !bar.dataset.posMs) return null;
    // Delegates to the top-level anchorTimeFor so the in-page math and the
    // node-tested math are the same function, not two copies to keep in sync.
    return anchorTimeFor(num(bar.dataset.posMs));
  }

  // The monotone non-decreasing time envelope over the row anchors: each row
  // keeps its own anchor time unless that would walk backwards from the
  // previous row's, in which case it inherits the previous value.
  //
  // With start anchors (see anchorTime) the raw sequence is already monotone
  // through a sub-agent (the parent's start precedes its children's). What is
  // left to resolve is genuine time OVERLAP: a top-level span can start before
  // an earlier top-level span's deeper child ends, so the depth-first row
  // order can still emit a row whose start precedes its predecessor's. The
  // carry-forward-max clamps such a row up to its predecessor's time, in
  // reading order — which is the order the pan actually walks. Both directions
  // of the row↔time map (syncPan forward, scrollTopForTime inverse) read this
  // one envelope, so they can never disagree.
  //
  // Rows without an anchor (no posMs — live-appended rows) pass through as
  // null and do not advance the carrier: they have no place on the collapsed
  // axis, and inventing one would map scrub positions onto rows the server has
  // not placed yet. Consumers walk past them instead — syncPan via anchorAt,
  // scrollTopForTime by skipping nulls in its scan.
  function monotoneAnchors(items) {
    var anchors = new Array(items.length);
    for (var i = 0; i < items.length; i++) anchors[i] = anchorTime(items[i]);
    return envelopeAnchors(anchors);
  }

  // The 95th-percentile work span, matching the server (buildTimeline). A
  // single outlier — a 20-minute CI run — otherwise draws the median span at
  // half a percent and flattens the whole waterfall back to identical stubs.
  function yardstick(durs) {
    if (!durs.length) return 1;
    var s = durs.slice().sort(function (a, b) { return a - b; });
    return Math.max(s[Math.min(Math.floor(s.length * 0.95), s.length - 1)], 1);
  }

  // ---- Timeline overview strip -------------------------------------------
  // Position each tick from the server-computed collapsed-time percentages, and
  // keep a viewport box in sync with the scrollable waterfall so a reader
  // scrolling 800 rows still knows where in the run they are.
  function layoutTimeline(root) {
    var track = root.querySelector('[data-wf-timeline] .tl-track');
    if (!track) return;
    track.querySelectorAll('.tl-tick').forEach(function (tick) {
      tick.style.left = clamp(parseFloat(tick.dataset.pos || '0')) + '%';
      tick.style.width = Math.max(clamp(parseFloat(tick.dataset.wid || '0')), 0.3) + '%';
    });
    syncTimelineViewport(root);
  }

  // The box marks the TIME window currently on screen — the visible slice of
  // the zoomed track — not the vertical row fraction it used to mirror. The
  // ticks it slides across are laid out on the collapsed time axis, so only a
  // time-window box lines up with them: the ticks inside the box are exactly
  // the spans whose bars are visible. (Row-fraction and time-fraction diverge
  // for real runs — the same non-linearity syncPan exists to absorb.)
  function syncTimelineViewport(root) {
    var rows = root.querySelector('[data-wf-rows]');
    var box = root.querySelector('[data-tl-viewport]');
    if (!rows || !box) return;
    var geom = trackViewport(rows);
    box.style.width = (geom.frac * 100) + '%';
    box.style.left = (geom.at * (1 - geom.frac) * 100) + '%';
    announceViewport(box, geom);
  }

  // Keep the slider's accessible value in step with the box: the window's
  // centre time, in whole seconds (aria-valuemax is CollapsedWallSecs). The
  // drag and keyboard paths move the box directly, so this runs from
  // syncTimelineViewport on the echo rather than from those paths.
  function announceViewport(box, geom) {
    var total = parseFloat(box.getAttribute('aria-valuemax') || '0');
    if (!(total > 0)) return;
    var centre = Math.round((geom.at * (1 - geom.frac) + geom.frac / 2) * total);
    box.setAttribute('aria-valuenow', String(centre));
    box.setAttribute('aria-valuetext', centre + 's into the run');
  }

  // The collapsed time axis, measured once and read by EVERY time↔pixel
  // conversion in the scrubber (#61) — the viewport box, the ruler labels,
  // syncPan's forward map, the pointer drag and the keyboard scrub. Mixing
  // scales across those is what made the box, the ticks and the bars disagree;
  // routing all five through one measurement is what makes that impossible.
  //
  // The 0–100% axis lives on the .wf-track column, NOT the whole .wf-row: the
  // row is `grid-template-columns: 214px 1fr` with a gap, and the sticky label
  // column sits to the LEFT of where bar percentages begin (layoutWaterfall
  // sets bar.style.left as a percentage of the track). Reading
  // clientWidth/scrollWidth over the whole row brackets the box and the ruler
  // `from` a label-column width early — measured: at zoom 2 scrolled to the end
  // the box claimed ticks sp15–sp29 while the bars on screen were sp17–sp29,
  // 3s of error on a 27s window.
  //
  //   inset  content-space x where the axis begins (behind the sticky label).
  //   axisW  the axis at the CURRENT zoom — the track column's laid-out width,
  //          which is the full zoomed width, not the visible slice.
  //   viewW  the slice of the axis actually on screen: the pane minus the label
  //          column the sticky header parks over it.
  //
  // The label column differs at the mobile breakpoint (120px), so the inset is
  // read from the DOM, never hardcoded. No caching: the callers (scroll, drag)
  // already run at event rate and a stale inset is worse than a layout read.
  function trackAxis(rows) {
    var trackEl = rows.querySelector('.wf-track');
    var inset = trackInset(rows, trackEl);
    var axisW = trackEl ? Math.max(trackEl.clientWidth, 1) : Math.max(rows.scrollWidth - inset, 1);
    var viewW = Math.min(Math.max(rows.clientWidth - inset, 1), axisW);
    return { inset: inset, axisW: axisW, viewW: viewW };
  }

  // The horizontal offset from the rows' content-box left edge to the track
  // column's left edge, in the pane's SCROLLED CONTENT coordinates — the same
  // space as scrollLeft and scrollWidth.
  //
  // Measured off getBoundingClientRect, not offsetLeft: nothing between
  // .wf-track and <body> is positioned (.wf-rows and .wf-row are both static),
  // so the track's offsetParent is the body and offsetLeft measures from the
  // PAGE — it carries the whole left gutter of the shell layout, which on a
  // wide viewport exceeds the pane's own width and collapsed the axis to
  // nothing. The rects are viewport-relative and therefore already shifted by
  // -scrollLeft, so adding scrollLeft back lands in content coordinates; the
  // inset is a layout constant and must NOT move as the pane pans.
  function trackInset(rows, trackEl) {
    if (!trackEl) return 0;
    var d = trackEl.getBoundingClientRect().left - rows.getBoundingClientRect().left;
    return Math.max(d + rows.scrollLeft, 0);
  }

  // The TIME window on screen as a fraction of the axis (`frac`) and how far
  // its travel is used up (`at`, 0..1) — the box's width and position.
  function trackViewport(rows) {
    var ax = trackAxis(rows);
    return viewportGeom(ax.axisW, ax.viewW, rows.scrollLeft);
  }

  function wireTimeline(root) {
    var rows = root.querySelector('[data-wf-rows]');
    if (rows) {
      // Only a VERTICAL move re-derives the pan. The pan itself writes
      // scrollLeft — which echoes back through this same listener — and the
      // timeline scrubber drives scrollLeft directly when the pane has no
      // vertical travel; re-deriving on those events would immediately
      // overwrite the position they just set.
      //
      // Seeded from the CURRENT scrollTop, not null: a null seed makes the
      // first scroll event of the page's life always look like a vertical
      // move. On a run whose rows all fit (no vertical travel, so scrollTop is
      // pinned at 0), that event is the scrubber's own horizontal write, and
      // syncPan answered it by snapping the pan back to the first row —
      // measured: the opening move of the first drag was reverted, and only
      // the second onwards took effect.
      var lastTop = rows.scrollTop;
      rows.addEventListener('scroll', function () {
        if (rows.scrollTop !== lastTop) {
          lastTop = rows.scrollTop;
          syncPan(root);
        } else {
          layoutRuler(root);
        }
        syncTimelineViewport(root);
      }, {passive: true});
    }
    root.querySelectorAll('.tl-tick').forEach(function (tick) {
      tick.addEventListener('click', function () { jumpToSpan(tick.dataset.spanjump, root); });
    });
    wireTimelineDrag(root);
    window.addEventListener('resize', function () { syncTimelineViewport(root); });
  }

  // The viewport box doubles as the scrubber Joe asked for: grab it and slide
  // to move through the run without wheeling through hundreds of rows. A drag
  // maps the box position to a window-centre time, then to the scrollTop whose
  // pan anchor lands there — scrollTop stays the single source of truth and
  // syncPan derives the pan exactly as a wheel scroll would. When the rows all
  // fit (no vertical travel) the scrubber drives scrollLeft directly instead:
  // it is the only pan control such a run has.
  function wireTimelineDrag(root) {
    var box = root.querySelector('[data-tl-viewport]');
    var track = root.querySelector('[data-wf-timeline] .tl-track');
    var rows = root.querySelector('[data-wf-rows]');
    if (!box || !track || !rows) return;
    var drag = null;

    // Keyboard operation: the box is a slider over the run's time axis
    // (role=slider in the markup). Arrow keys step the pan by one viewport
    // (PageUp/Down by three), Home/End jump to the start/end of the run. This
    // is the only pan control a run whose rows all fit the pane has — the
    // wheel-driven pan cannot move without vertical travel — so the drag being
    // pointer-only left a keyboard-only reader no route to it (#61).
    box.addEventListener('keydown', function (e) {
      var geom = trackViewport(rows);
      var step = geom.frac > 0 ? geom.frac : 0.05;
      var at = geom.at;
      switch (e.key) {
        case 'ArrowLeft': case 'ArrowDown': at -= step; break;
        case 'ArrowRight': case 'ArrowUp': at += step; break;
        case 'PageDown': at -= step * 3; break;
        case 'PageUp': at += step * 3; break;
        case 'Home': at = 0; break;
        case 'End': at = 1; break;
        default: return;
      }
      e.preventDefault();
      scrubTo(rows, Math.min(Math.max(at, 0), 1));
    });

    // Drive the pan to a box position `at` (0..1 over the box's travel),
    // honouring the same vertical-travel fork the pointer drag uses: with
    // vertical travel the scrub goes through scrollTop so syncPan re-derives
    // the pan; without, it writes scrollLeft directly. Shared by the keyboard
    // handler and the pointer move so both scales agree (#61 min-width note).
    function scrubTo(rowsEl, at) {
      var geom = trackViewport(rowsEl);
      var hMax = rowsEl.scrollWidth - rowsEl.clientWidth;
      if (hMax <= 0) return;
      var vMax = rowsEl.scrollHeight - rowsEl.clientHeight;
      if (vMax > 0) {
        // The window-centre time `at` points at, on the collapsed axis — over
        // the TRACK, the same scale trackViewport draws the box from. Deriving
        // it over scrollWidth (which includes the label column) reintroduced
        // the exact bias this change exists to remove, and put the drag on a
        // different scale from the box it was dragging (#61).
        var ax = trackAxis(rowsEl);
        var tc = centreTimeForScrollLeft(
          at * Math.max(ax.axisW - ax.viewW, 0), collapsedWallMS(root), ax.axisW, ax.viewW);
        rowsEl.scrollTop = scrollTopForTime(rowsEl, tc); // scroll listener re-derives the pan
      } else {
        rowsEl.scrollLeft = at * hMax;
        layoutRuler(root);
      }
      box.style.left = (at * (1 - geom.frac) * 100) + '%';
      announceViewport(box, { frac: geom.frac, at: at });
    }

    box.addEventListener('pointerdown', function (e) {
      if (e.button) return; // primary button/touch only
      e.preventDefault();
      box.setPointerCapture(e.pointerId);
      box.classList.add('tl-dragging');
      // Armed even when there is nothing to scrub. A run with no horizontal
      // overflow (zoom 1 and the last span ending before the axis end) gets a
      // full-width box covering every tick, and returning here left `drag`
      // null — so release() bailed and the click-forwarding below never ran,
      // killing the jump affordance for exactly the runs where the box is
      // useless as a scrubber. The move handler is what declines to scrub;
      // arming is only what lets a click still find the tick underneath.
      drag = { x: e.clientX, left: box.offsetLeft, moved: false };
    });
    box.addEventListener('pointermove', function (e) {
      if (!drag) return;
      var dx = e.clientX - drag.x;
      if (Math.abs(dx) > 3) drag.moved = true;
      // Decode the pointer through the SAME fraction the box was drawn from
      // (trackViewport): CSS min-width can clamp a narrow box on a long run,
      // and measuring offsetWidth here put the drag on a different scale from
      // syncTimelineViewport's draw, so the box's resting position decoded to
      // a different `at` than it was painted with (#61).
      var geom = trackViewport(rows);
      var boxPx = geom.frac * track.clientWidth;
      var maxLeft = Math.max(track.clientWidth - boxPx, 0);
      if (maxLeft <= 0) return;
      var at = Math.min(Math.max(drag.left + dx, 0), maxLeft) / maxLeft;
      scrubTo(rows, at);
    });
    function release(e) {
      if (!drag) return;
      var wasDrag = drag.moved;
      drag = null;
      box.classList.remove('tl-dragging');
      // The box overlays the ticks, so an undragged click on it is forwarded to
      // the tick underneath rather than swallowed — the jump affordance its old
      // pointer-events: none protected.
      if (!wasDrag && e.type === 'pointerup' && document.elementsFromPoint) {
        var under = document.elementsFromPoint(e.clientX, e.clientY);
        for (var i = 0; i < under.length; i++) {
          if (under[i].classList && under[i].classList.contains('tl-tick')) { under[i].click(); break; }
        }
      }
    }
    box.addEventListener('pointerup', release);
    box.addEventListener('pointercancel', release);
  }

  // The scrollTop whose pan anchor (syncPan) lands nearest the given collapsed-
  // axis time: find where t falls between consecutive rows' anchor times and
  // map that fractional row index back through the anchor's own row↔scroll
  // relation.
  //
  // The walk runs over the MONOTONE start-anchor envelope (monotoneAnchors).
  // The old scan ran a first crossing over raw MIDPOINT anchors, which a
  // sub-agent breaks (the parent row precedes its children but its midpoint
  // follows them): the scan stopped on the parent for every t inside the
  // excursion, collapsing the whole sub-agent onto one row step, then leaping
  // tens of rows the instant t crossed the parent's midpoint. Over the
  // envelope the crossing is the nearest anchor, so t inside a sub-agent
  // resolves to a row inside it, and the map agrees with syncPan's forward
  // direction by construction.
  function scrollTopForTime(rows, t) {
    var items = rows.children;
    var vMax = rows.scrollHeight - rows.clientHeight;
    if (items.length < 2 || vMax <= 0) return 0;
    var anchors = monotoneAnchors(items);
    var prev = null, prevI = -1;
    for (var i = 0; i < items.length; i++) {
      if (anchors[i] === null) continue;
      prev = anchors[i]; prevI = i;
      break;
    }
    if (prev === null) return 0;
    if (t <= prev) return prevI / (items.length - 1) * vMax;
    for (var j = prevI + 1; j < items.length; j++) {
      var ti = anchors[j];
      if (ti === null) continue;
      if (ti >= t) {
        var fi = (j - 1) + (ti > prev ? (t - prev) / (ti - prev) : 0);
        fi = Math.min(Math.max(fi, 0), items.length - 1);
        return fi / (items.length - 1) * vMax;
      }
      prev = ti;
    }
    return vMax;
  }

  // The axis pans, so the ruler labels the WINDOW currently in view rather than
  // the whole run — a fixed 0→total ruler would be wrong for every scroll
  // position but the first. Times are working time (idle collapsed out), which
  // is the axis the bars are drawn on.
  function layoutRuler(root) {
    var ticks = root.querySelectorAll('.wf-tick');
    var rows = root.querySelector('[data-wf-rows]');
    var pcts = [0, 25, 50, 75, 100];
    if (ticks.length !== pcts.length || !rows) return;
    var total = collapsedWallMS(root);
    // The window comes from trackViewport — the same measurement the timeline
    // box uses — so the ruler's `from` and the box's left edge label the same
    // instant. Deriving it here from whole-row fractions (the old code)
    // carried the label-column bias a second time (#61).
    var geom = trackViewport(rows);
    var from = geom.at * (1 - geom.frac) * total;
    ticks.forEach(function (tick, i) {
      tick.textContent = secs(from + geom.frac * total * pcts[i] / 100) + 's';
    });
  }



  function layoutCategoryBar(root) {
    root.querySelectorAll('.cat-seg').forEach(function (seg) {
      seg.style.width = clamp(parseFloat(seg.dataset.pct || '0')) + '%';
    });
  }

  // ---- Category colors for an unmapped vocabulary ------------------------
  // The category set is OPEN (ADR-0009), and trajectory.css can only hard-map
  // the recommended names. Everything else used to collapse onto one neutral
  // grey, so an agent that labelled its run with its own vocabulary — SDLC
  // phases, most often — got a waterfall with no color information at all.
  //
  // Here each unmapped category gets a color hashed from its NAME, so it is
  // stable across reloads, across runs, and between the initial render and a
  // live-appended span, without any server round-trip or stored palette.
  //
  // "Unmapped" is resolved against the stylesheet rather than a duplicated name
  // list: an element whose computed `--cat` still equals `--cat-other` was not
  // claimed by any `[data-cat="…"]` rule. That keeps trajectory.css the single
  // source of truth — mapping a new category there automatically stops the hash
  // from applying, with nothing to keep in sync here.
  var CAT_OTHER = '';
  var catColors = {};

  // FNV-1a over the UTF-16 units of the name, QUANTIZED onto a ring of twelve
  // slots rather than mapped onto the continuous hue circle.
  //
  // The continuous version was tried first and is wrong: hue is effectively
  // uniform-random, so two categories in the same run land a couple of degrees
  // apart often enough to matter (the first run this was tested on produced
  // 109.2° and 112.4° — indistinguishable). Quantizing means two unmapped
  // categories either get visibly different colors or the SAME one; near-misses,
  // the only genuinely misleading outcome, cannot happen.
  //
  // Lightness alternates with slot parity, so even adjacent slots differ in
  // value as well as hue and stay apart for a red/green-colorblind reader.
  // Saturation sits below the hand-picked palette's on purpose: generated colors
  // read as a muted family, distinct from the vivid categories the design named.
  var HASH_SLOTS = 12;
  function hashCatColor(cat) {
    var h = 2166136261;
    for (var i = 0; i < cat.length; i++) {
      h ^= cat.charCodeAt(i);
      h = (h * 16777619) >>> 0;
    }
    var slot = h % HASH_SLOTS;
    // Offset by half a step so slots fall between, not on, the primary hues.
    var hue = slot * (360 / HASH_SLOTS) + 15;
    return 'hsl(' + hue + ', 52%, ' + (slot % 2 ? 58 : 74) + '%)';
  }

  // Paint every [data-cat] element under root whose category the stylesheet did
  // not claim. Resolution is cached per category NAME (one getComputedStyle per
  // distinct category, not per element), because a 500-span run holds thousands
  // of [data-cat] elements and probing each one would thrash style recalc.
  function paintCategoryColors(root) {
    if (!CAT_OTHER) {
      CAT_OTHER = getComputedStyle(document.documentElement).getPropertyValue('--cat-other').trim();
      if (!CAT_OTHER) return; // stylesheet not loaded; leave the CSS default alone
    }
    root.querySelectorAll('[data-cat]').forEach(function (el) {
      var cat = el.dataset.cat;
      if (!cat || el.style.getPropertyValue('--cat')) return;
      var color = catColors[cat];
      if (color === undefined) {
        // Probe before writing anything: this element still carries whatever
        // the stylesheet resolved, which is exactly the question being asked.
        var resolved = getComputedStyle(el).getPropertyValue('--cat').trim();
        color = (resolved === CAT_OTHER) ? hashCatColor(cat) : '';
        catColors[cat] = color;
      }
      if (color) el.style.setProperty('--cat', color);
    });
  }

  function num(v) { var n = parseInt(v, 10); return isNaN(n) ? 0 : n; }
  function clamp(n) { if (n < 0) return 0; if (n > 100) return 100; return n; }

  // ---- Span → stream cross-highlight ------------------------------------
  function wireWaterfallJumps(root) {
    root.querySelectorAll('.wf-row').forEach(function (row) {
      row.addEventListener('click', function () { jumpToSpan(row.dataset.spanjump, root); });
    });
  }

  function jumpToSpan(spanID, root) {
    root.querySelectorAll('.wf-row.wf-selected').forEach(function (r) { r.classList.remove('wf-selected'); });
    var wfRow = root.querySelector('.wf-row[data-spanjump="' + cssEsc(spanID) + '"]');
    if (wfRow) wfRow.classList.add('wf-selected');
    var turn = root.querySelector('.turn[data-turnrow="' + cssEsc(spanID) + '"]');
    if (!turn) return;
    var det = turn.querySelector('details.turn-collapse');
    if (det) det.open = true;

    // The activity stream is its own scroll pane, and on a long run it sits well
    // below the fold. A plain scrollIntoView on the turn therefore scrolled the
    // PANE — correctly, but invisibly, because the pane itself was off-screen —
    // and a click on a waterfall row looked like it did nothing at all.
    //
    // So do both, outer first: bring the stream into the viewport, then centre
    // the turn inside it. Computed from rects rather than a second
    // scrollIntoView, because nested scrollers make the implicit version's
    // behaviour hard to predict.
    var smooth = prefersReduced() ? 'auto' : 'smooth';
    var pane = scrollParent(turn);
    if (pane && pane !== document.scrollingElement) {
      pane.scrollIntoView({ block: 'nearest', behavior: smooth });
      var delta = turn.getBoundingClientRect().top - pane.getBoundingClientRect().top;
      pane.scrollTo({ top: pane.scrollTop + delta - (pane.clientHeight - turn.offsetHeight) / 2, behavior: smooth });
    } else {
      turn.scrollIntoView({ block: 'center', behavior: smooth });
    }

    turn.classList.remove('wf-flash');
    void turn.offsetWidth; // restart the animation
    turn.classList.add('wf-flash');
    setTimeout(function () { turn.classList.remove('wf-flash'); }, 900);
  }

  // The nearest ancestor that actually scrolls vertically, or the document.
  function scrollParent(el) {
    for (var p = el.parentElement; p; p = p.parentElement) {
      var oy = getComputedStyle(p).overflowY;
      if ((oy === 'auto' || oy === 'scroll') && p.scrollHeight > p.clientHeight) return p;
    }
    return document.scrollingElement;
  }


  function cssEsc(s) { return (window.CSS && CSS.escape) ? CSS.escape(s) : String(s).replace(/"/g, '\\"'); }
  function prefersReduced() { return window.matchMedia && matchMedia('(prefers-reduced-motion: reduce)').matches; }

  // ---- Reactions ---------------------------------------------------------
  var REACT_PALETTE = ['🔥', '👍', '👀', '🎯', '🙏', '🚀', '✅', '🐛'];

  // A signed-out click on an annotation control routes to login instead of
  // silently no-oping (the write endpoints would 401 anyway); ?next returns
  // the user to this run once the session exists.
  function requireLogin() {
    window.location.href = '/login?next=' + encodeURIComponent(window.location.pathname);
  }

  function wireReactions(root, runID, canWrite) {
    root.querySelectorAll('[data-react-cluster]').forEach(function (cluster) {
      cluster.querySelectorAll('.react-pill').forEach(function (pill) {
        pill.addEventListener('click', function () {
          if (!canWrite) { requireLogin(); return; }
          togglePill(runID, cluster, pill);
        });
      });
      var add = cluster.querySelector('[data-react-add]');
      if (add) add.addEventListener('click', function () {
        if (!canWrite) { requireLogin(); return; }
        openPicker(runID, cluster, add);
      });
    });
  }

  function anchorBody(cluster, emoji) {
    var body = { anchor_type: cluster.dataset.anchorType, emoji: emoji };
    if (cluster.dataset.spanId) body.anchor_ref = { span_id: cluster.dataset.spanId };
    else body.anchor_ref = {};
    return body;
  }

  // A reaction write failed for a reason other than "not signed in": surface it
  // rather than swallowing it (#66). A small transient role="status" toast near
  // the cluster tells the reader to retry instead of the click silently
  // appearing to do nothing.
  function flashReactError(cluster) {
    var existing = cluster.querySelector('.react-error');
    if (existing) existing.remove();
    var el = document.createElement('span');
    el.className = 'react-error';
    el.setAttribute('role', 'status');
    el.textContent = 'Could not react — try again.';
    cluster.appendChild(el);
    setTimeout(function () { if (el.parentNode) el.remove(); }, 3500);
  }

  function togglePill(runID, cluster, pill) {
    var on = pill.getAttribute('aria-pressed') === 'true';
    var emoji = pill.dataset.emoji;
    var method = on ? 'DELETE' : 'POST';
    reactionFetch(runID, method, anchorBody(cluster, emoji)).then(function (res) {
      if (!res.ok) {
        if (res.status === 401) { requireLogin(); return; }
        flashReactError(cluster);
        return;
      }
      var countEl = pill.querySelector('.react-count');
      var n = parseInt(countEl.textContent, 10) || 0;
      n = on ? Math.max(n - 1, 0) : n + 1;
      countEl.textContent = String(n);
      pill.setAttribute('aria-pressed', on ? 'false' : 'true');
      pill.classList.toggle('on', !on);
      if (n === 0 && on) pill.remove();
    });
  }

  function reactFor(runID, cluster, emoji) {
    // Reacting from the picker: an existing pill (whether or not the viewer has
    // already reacted with it) is toggled — reacting the same emoji again turns
    // it off, exactly like clicking the pill itself does — otherwise a fresh
    // pill is created and posted.
    var existing = cluster.querySelector('.react-pill[data-emoji="' + cssEsc(emoji) + '"]');
    if (existing) {
      togglePill(runID, cluster, existing);
      return;
    }
    reactionFetch(runID, 'POST', anchorBody(cluster, emoji)).then(function (res) {
      if (!res.ok) {
        if (res.status === 401) { requireLogin(); return; }
        flashReactError(cluster);
        return;
      }
      var pill = document.createElement('button');
      pill.type = 'button';
      pill.className = 'react-pill on';
      pill.dataset.emoji = emoji;
      pill.setAttribute('aria-pressed', 'true');
      pill.setAttribute('aria-label', 'React ' + emoji + ', 1 so far');
      pill.innerHTML = '<span class="react-emoji"></span> <span class="react-count">1</span>';
      pill.querySelector('.react-emoji').textContent = emoji;
      pill.addEventListener('click', function () { togglePill(runID, cluster, pill); });
      cluster.insertBefore(pill, cluster.querySelector('[data-react-add]'));
    });
  }

  // reactionFetch resolves to {ok, status} (never rejects) so callers can tell
  // "not signed in" (401 → route to login) apart from any other failure (surface
  // an inline error) rather than treating every non-2xx the same way (#66).
  function reactionFetch(runID, method, body) {
    return fetch('/v1/artifacts/' + encodeURIComponent(runID) + '/reactions', {
      method: method,
      headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf() },
      credentials: 'same-origin',
      body: JSON.stringify(body)
    }).then(function (r) { return { ok: r.ok, status: r.status }; })
      .catch(function () { return { ok: false, status: 0 }; });
  }

  // The one open picker, so a second click on the SAME ＋ dismisses it. The
  // doc-level dismiss listener deliberately ignores clicks on the trigger
  // (else close-then-reopen race), so without this the trigger could only ever
  // (re)open — clicking ＋ again looked like it did nothing.
  var activePicker = null;

  function openPicker(runID, cluster, add) {
    if (activePicker && activePicker.trigger === add) { activePicker.close(true); return; }
    if (activePicker) activePicker.close(false);
    if (activeCommentComposer) activeCommentComposer.close(false);
    var pick = document.createElement('div');
    pick.className = 'react-picker';
    document.body.appendChild(pick);
    var r = add.getBoundingClientRect();
    pick.style.left = (window.scrollX + r.left) + 'px';
    pick.style.top = (window.scrollY + r.bottom + 6) + 'px';

    var buttons = [];
    var closed = false;
    // Single teardown: remove the picker, drop listeners, and restore focus to the
    // ＋ trigger (SPEC-0004 Keyboard Navigation & Focus Management — MANDATORY).
    function close(restoreFocus) {
      if (closed) return;
      closed = true;
      if (activePicker && activePicker.trigger === add) activePicker = null;
      pick.remove();
      document.removeEventListener('click', onDocClick, true);
      pick.removeEventListener('keydown', onKeydown);
      if (restoreFocus && add && document.contains(add)) add.focus();
    }
    function onDocClick(e) {
      if (!pick.contains(e.target) && e.target !== add) close(false);
    }
    // Trap Tab within the picker and dismiss on Escape.
    function onKeydown(e) {
      if (e.key === 'Escape') { e.preventDefault(); close(true); return; }
      if (e.key !== 'Tab' || buttons.length === 0) return;
      var firstBtn = buttons[0];
      var lastBtn = buttons[buttons.length - 1];
      if (e.shiftKey && document.activeElement === firstBtn) {
        e.preventDefault(); lastBtn.focus();
      } else if (!e.shiftKey && document.activeElement === lastBtn) {
        e.preventDefault(); firstBtn.focus();
      }
    }
    // A single, clean click path per palette button (#66 — previously TWO
    // competing listeners raced: an original pick.remove()+reactFor() handler
    // PLUS a second close(true) handler added afterward, which made the
    // optimistic pill insert unreliable): close the picker with focus restore
    // FIRST, then post the reaction and let reactFor insert/increment the pill
    // on success.
    REACT_PALETTE.forEach(function (emoji) {
      var b = document.createElement('button');
      b.type = 'button';
      b.textContent = emoji;
      b.setAttribute('aria-label', 'React ' + emoji);
      b.addEventListener('click', function () {
        close(true);
        reactFor(runID, cluster, emoji);
      });
      pick.appendChild(b);
      buttons.push(b);
    });
    pick.addEventListener('keydown', onKeydown);
    if (buttons.length) buttons[0].focus();
    // Defer the outside-click listener so the click that opened the picker
    // does not immediately close it. Capture phase so it fires before row handlers.
    activePicker = { trigger: add, close: close };
    setTimeout(function () { document.addEventListener('click', onDocClick, true); }, 0);
  }

  // ---- Comment anchoring (span + selection) ------------------------------
  // wireComments wires two independent things behind one gate:
  //   1. the RUN panel's composer form — whole-run (unanchored) comments and
  //      the select-text-to-comment flow (wireSelection, below) — unchanged
  //      from before #58, still an HTMX form post.
  //   2. every per-span/per-turn "💬 comment" button (comment-anchor-btn):
  //      instead of scrolling the anchor over to that far-away RUN panel
  //      form, a click opens a small floating composer AT the clicked line
  //      (openCommentComposer, mirroring openPicker's popover pattern right
  //      above), which posts straight to the same POST /{id}/comments
  //      endpoint the form uses (#58).
  // Both a signed-out click on a span button (previously a silent no-op —
  // the button rendered but was never wired when the RUN panel form was
  // absent) and one on the react-add trigger route to /login?next=,
  // consistent with the reaction affordance fixed in #41.
  //
  // Returns a handle exposing wireCommentButtons so a live-appended stream
  // row's button (wireLive, below) can be wired against the same runID/
  // canWrite closure the initial page load used.
  function wireComments(root, runID, canWrite) {
    var form = root.querySelector('[data-comment-form]');
    var chip = form && form.querySelector('[data-anchor-chip]');
    var chipLabel = form && form.querySelector('[data-anchor-label]');
    var fStart = form && form.querySelector('[data-f-start]');
    var fEnd = form && form.querySelector('[data-f-end]');
    var fQuote = form && form.querySelector('[data-f-quote]');
    var textarea = form && form.querySelector('#comment-body');

    function clearAnchor() {
      if (!form) return;
      fStart.value = ''; fEnd.value = ''; fQuote.value = '';
      if (chip) chip.hidden = true;
    }
    function setSelection(start, end, quote) {
      if (!form) return;
      clearAnchor();
      fStart.value = String(start); fEnd.value = String(end); fQuote.value = quote;
      if (chipLabel) chipLabel.textContent = 'on “' + quote.slice(0, 34) + '”';
      if (chip) chip.hidden = false;
      if (textarea) textarea.focus();
    }

    if (form) {
      var clearBtn = form.querySelector('[data-anchor-clear]');
      if (clearBtn) clearBtn.addEventListener('click', clearAnchor);

      // Clear the selection state after a successful HTMX comment post.
      form.addEventListener('htmx:afterRequest', function (e) {
        if (e.detail && e.detail.successful) { clearAnchor(); if (textarea) textarea.value = ''; }
      });

      wireSelection(root, setSelection);
    }

    function wireCommentButtons(scope) {
      scope.querySelectorAll('[data-comment-span]').forEach(function (btn) {
        btn.addEventListener('click', function () {
          if (!canWrite) { requireLogin(); return; }
          openCommentComposer(root, runID, btn);
        });
      });
    }
    wireCommentButtons(root);

    return { wireCommentButtons: wireCommentButtons };
  }

  // A single floating comment composer open at a time (mirrors the reaction
  // picker's implicit singleton — clicking a second "💬 comment" button
  // replaces, rather than stacks on top of, the first).
  var activeCommentComposer = null;

  // Opens a labeled, focus-trapped floating composer at the clicked span/turn
  // button: a textarea + Post/Cancel, Escape to dismiss, focus restored to the
  // trigger on close (SPEC-0004 Keyboard Navigation & Focus Management —
  // MANDATORY, same bar as openPicker above). Posting submits a
  // trajectory_span-anchored comment (span_id = the button's data-comment-span)
  // to the same `POST /{id}/comments` endpoint the RUN panel form uses; the
  // server-rendered comment partial it returns is appended to the RUN panel's
  // #comment-list (mirroring the form's own hx-swap="beforeend") and the
  // Comments count is bumped, so the new comment is visible in the panel
  // without a full reload — the anchor visibly attached at the point of
  // authorship even though the record of it lives in the panel thread (#58).
  function openCommentComposer(root, runID, trigger) {
    if (activeCommentComposer && activeCommentComposer.trigger === trigger) {
      activeCommentComposer.close(true);
      return;
    }
    if (activeCommentComposer) activeCommentComposer.close(false);

    var spanID = trigger.dataset.commentSpan;
    var label = trigger.dataset.commentName || spanID;
    var taID = 'inline-comment-' + Math.random().toString(36).slice(2);

    var box = document.createElement('div');
    box.className = 'comment-inline';
    box.setAttribute('role', 'group');
    box.setAttribute('aria-label', 'Comment on ' + label);

    var heading = document.createElement('p');
    heading.className = 'comment-inline-label';
    heading.textContent = 'commenting on ' + label;
    box.appendChild(heading);

    var lbl = document.createElement('label');
    lbl.className = 'sr-only';
    lbl.setAttribute('for', taID);
    lbl.textContent = 'Comment on ' + label;
    box.appendChild(lbl);

    var ta = document.createElement('textarea');
    ta.id = taID;
    ta.rows = 3;
    ta.placeholder = 'comment on this span…';
    box.appendChild(ta);

    var err = document.createElement('p');
    err.className = 'comment-inline-error';
    err.setAttribute('role', 'status');
    err.hidden = true;
    box.appendChild(err);

    var foot = document.createElement('div');
    foot.className = 'comment-inline-foot';
    var cancelBtn = document.createElement('button');
    cancelBtn.type = 'button'; cancelBtn.className = 'comment-inline-cancel'; cancelBtn.textContent = 'Cancel';
    var postBtn = document.createElement('button');
    postBtn.type = 'button'; postBtn.className = 'comment-inline-post'; postBtn.textContent = 'Post';
    foot.appendChild(cancelBtn); foot.appendChild(postBtn);
    box.appendChild(foot);

    document.body.appendChild(box);

    // Position at the trigger, clamped so a span near the right/bottom edge
    // doesn't render the composer off-screen.
    var r = trigger.getBoundingClientRect();
    var maxLeft = window.scrollX + document.documentElement.clientWidth - box.offsetWidth - 12;
    var left = Math.min(window.scrollX + r.left, Math.max(maxLeft, window.scrollX + 12));
    box.style.left = left + 'px';
    box.style.top = (window.scrollY + r.bottom + 6) + 'px';

    var focusables = [ta, cancelBtn, postBtn];
    var closed = false;
    function close(restoreFocus) {
      if (closed) return;
      closed = true;
      activeCommentComposer = null;
      box.remove();
      document.removeEventListener('click', onDocClick, true);
      box.removeEventListener('keydown', onKeydown);
      if (restoreFocus && trigger && document.contains(trigger)) trigger.focus();
    }
    function onDocClick(e) {
      if (!box.contains(e.target) && e.target !== trigger && !trigger.contains(e.target)) close(false);
    }
    // Trap Tab within the composer and dismiss on Escape.
    function onKeydown(e) {
      if (e.key === 'Escape') { e.preventDefault(); close(true); return; }
      if (e.key !== 'Tab') return;
      var first = focusables[0], last = focusables[focusables.length - 1];
      if (e.shiftKey && document.activeElement === first) {
        e.preventDefault(); last.focus();
      } else if (!e.shiftKey && document.activeElement === last) {
        e.preventDefault(); first.focus();
      }
    }
    box.addEventListener('keydown', onKeydown);
    cancelBtn.addEventListener('click', function () { close(true); });
    postBtn.addEventListener('click', function () {
      var body = ta.value.trim();
      if (!body) { ta.focus(); return; }
      err.hidden = true;
      postBtn.disabled = true; cancelBtn.disabled = true; ta.disabled = true;
      // application/x-www-form-urlencoded, matching the RUN panel <form>'s
      // default enctype: the server side (webbin.go handleWebComment) only
      // calls r.ParseForm(), which does not parse multipart/form-data, so a
      // FormData body here would silently arrive as an empty form.
      var params = new URLSearchParams();
      params.set('span_id', spanID);
      params.set('body', body);
      fetch('/' + encodeURIComponent(runID) + '/comments', {
        method: 'POST',
        headers: { 'Content-Type': 'application/x-www-form-urlencoded', 'X-CSRF-Token': csrf() },
        credentials: 'same-origin',
        body: params.toString()
      }).then(function (resp) {
        if (!resp.ok) throw new Error('post failed');
        return resp.text();
      }).then(function (html) {
        appendCommentHTML(root, html);
        close(true);
      }).catch(function () {
        postBtn.disabled = false; cancelBtn.disabled = false; ta.disabled = false;
        err.hidden = false; err.textContent = 'Could not post comment — try again.';
        ta.focus();
      });
    });

    activeCommentComposer = { close: close, trigger: trigger };
    ta.focus();
    // Defer the outside-click listener so the click that opened the composer
    // does not immediately close it. Capture phase so it fires before row
    // handlers (matches openPicker above).
    setTimeout(function () { document.addEventListener('click', onDocClick, true); }, 0);
  }

  // Appends the server-rendered comment partial (already HTML-escaped by
  // html/template — the same trust boundary the RUN panel form's own
  // hx-swap="beforeend" HTMX post relies on) to the RUN panel's #comment-list,
  // dropping the "No comments yet" placeholder if this is the first comment,
  // and bumps the Comments panel-heading count so both stay in agreement with
  // no full-page reload (#58).
  function appendCommentHTML(root, html) {
    var list = root.querySelector('#comment-list');
    if (!list) return;
    var empty = list.querySelector('.comments-empty');
    if (empty) empty.remove();
    var tmp = document.createElement('div');
    tmp.innerHTML = html;
    while (tmp.firstChild) list.appendChild(tmp.firstChild);
    var count = root.querySelector('#comments-h .count');
    if (count) count.textContent = String((num(count.textContent) || 0) + 1);
  }

  // Floating selection toolbar over the activity stream: on a text selection,
  // offer "comment" (a text_selection anchor carrying the quote, ≤34 shown as
  // context) — the design's select→comment affordance.
  function wireSelection(root, setSelection) {
    var stream = root.querySelector('[data-webselectable]');
    if (!stream) return;
    var bar = null;
    function removeBar() { if (bar) { bar.remove(); bar = null; } }

    document.addEventListener('selectionchange', function () {
      var sel = window.getSelection();
      if (!sel || sel.isCollapsed || sel.rangeCount === 0) { removeBar(); return; }
      var range = sel.getRangeAt(0);
      if (!stream.contains(range.commonAncestorContainer)) { removeBar(); return; }
      var text = sel.toString().trim();
      if (!text) { removeBar(); return; }
      removeBar();
      bar = document.createElement('div');
      bar.className = 'sel-toolbar';
      var b = document.createElement('button');
      b.type = 'button';
      b.textContent = '💬 comment';
      b.addEventListener('mousedown', function (ev) { ev.preventDefault(); });
      b.addEventListener('click', function () {
        // Offsets are relative to the stream's text content; the server stores
        // the quote self-describingly, so approximate offsets are acceptable
        // (SPEC-0006 text_selection carries its own quote).
        var start = streamOffset(stream, range.startContainer, range.startOffset);
        setSelection(start, start + text.length, text);
        removeBar();
        window.getSelection().removeAllRanges();
      });
      bar.appendChild(b);
      document.body.appendChild(bar);
      var rect = range.getBoundingClientRect();
      bar.style.left = (window.scrollX + rect.left) + 'px';
      bar.style.top = (window.scrollY + rect.top - 38) + 'px';
    });
  }

  function streamOffset(stream, node, offset) {
    var walker = document.createTreeWalker(stream, NodeFilter.SHOW_TEXT, null);
    var total = 0, n;
    while ((n = walker.nextNode())) {
      if (n === node) return total + offset;
      total += n.textContent.length;
    }
    return total;
  }

  // ---- Lazy span output --------------------------------------------------
  function wireLazyOutput(root) {
    root.querySelectorAll('[data-output-load]').forEach(function (btn) {
      btn.addEventListener('click', function () {
        var pre = btn.closest('.output-pre');
        var url = pre.dataset.outputUrl;
        btn.disabled = true;
        btn.textContent = 'Loading…';
        fetch(url, { credentials: 'same-origin' }).then(function (r) { return r.text(); }).then(function (text) {
          pre.textContent = text;
        }).catch(function () { btn.textContent = 'Failed to load'; btn.disabled = false; });
      });
    });
  }

  // ---- Live SSE span stream ----------------------------------------------
  // A live span updates three things, all derived from the same span rows so
  // they never disagree (mirroring the server's SPEC-0004 "Derived Run
  // Statistics" invariant, kept client-side across the live tail):
  //   1. the waterfall (bar + ruler geometry);
  //   2. the activity stream (an appended turn, nested under its sub-agent
  //      parent if one is already on the page — #38 review note 2); and
  //   3. the RUN panel's live-derivable stats: wall time, span/tool-call
  //      counts, the sub-agent count in the legend, and the time-by-category
  //      bar (#38 review note 2).
  // The one figure NOT kept live is the tokens tile: it shows the run header's
  // agent-reported total, which is not part of the span events. The per-span
  // token_count DOES ride the SSE payload (streamSpanView, internal/httpapi/
  // stream.go) and lands in each appended row's meta line; the tile itself
  // reflects the value as of page load/reconnect and is intentionally left
  // alone rather than faked.
  function wireLive(root, canWrite, commentsHandle) {
    var wf = root.querySelector('.waterfall');
    if (!wf || wf.dataset.live !== '1' || typeof EventSource === 'undefined') return;
    var runID = wf.dataset.runId;
    var region = root.querySelector('[data-live-region]');
    var seen = {};
    root.querySelectorAll('.wf-row[data-spanjump]').forEach(function (r) { seen[r.dataset.spanjump] = true; });
    var wfRows = root.querySelector('[data-wf-rows]');
    var stream = root.querySelector('#stream');

    var es = new EventSource('/v1/runs/' + encodeURIComponent(runID) + '/stream');
    es.addEventListener('span', function (ev) {
      var span;
      try { span = JSON.parse(ev.data); } catch (e) { return; }
      if (!span || seen[span.span_id]) return;
      seen[span.span_id] = true;
      appendWaterfallRow(wfRows, span, runID);
      // Pin the pan to the bottom BEFORE relayout when the reader is parked
      // there watching spans stream in: without it each append grows
      // items.length and scrollHeight, so the fractional row index their
      // unchanged scrollTop resolves to drifts to an EARLIER point in the run
      // and the view walks backwards under them (#61 live-run drift).
      if (wfRows && wfRows.scrollHeight - wfRows.clientHeight - wfRows.scrollTop <= 48) wfRows._panPin = true;
      var wall = layoutWaterfall(root);
      layoutRuler(root);
      if (stream) appendStreamRow(stream, span, runID, canWrite, commentsHandle);
      refreshLiveStats(root, wall);
      // After every node this span added (waterfall row, legend entry, stream
      // row), so a live span in a category the stylesheet does not map picks up
      // the same hashed color the initial render would have given it.
      paintCategoryColors(root);
      if (region) region.textContent = 'Span added: ' + (span.name || span.span_id);
    });
    es.addEventListener('status', function (ev) {
      var data;
      try { data = JSON.parse(ev.data); } catch (e) { return; }
      if (data && data.status === 'closed') {
        es.close();
        var badge = root.querySelector('[data-live-badge]');
        if (badge) badge.remove();
        if (region) region.textContent = 'Run complete.';
      }
    });
    es.onerror = function () { /* EventSource auto-reconnects with Last-Event-ID */ };
  }

  // Recompute the RUN panel's live-derivable figures from the current DOM
  // state (every `.wf-bar` the waterfall now holds, replay + live alike), so
  // there is one source of truth and no incremental counter to drift. Cheap
  // for the span counts a live run realistically reaches.
  function refreshLiveStats(root, wall) {
    var bars = root.querySelectorAll('.wf-bar');
    var spanCount = bars.length, toolCalls = 0, subAgents = 0;
    var catMs = {};
    bars.forEach(function (bar) {
      var row = bar.closest('.wf-row');
      var dur = num(bar.dataset.durMs);
      if (bar.dataset.cat) catMs[bar.dataset.cat] = (catMs[bar.dataset.cat] || 0) + dur;
      if (row && row.querySelector('.tool-chip')) toolCalls++;
      if (row && row.classList.contains('wf-subagent')) subAgents++;
    });

    var metaLine = root.querySelector('.app-header .artifact-meta');
    if (metaLine) metaLine.textContent = spanCount + ' spans · ' + secs(wall) + 's';

    var legendMeta = root.querySelector('.wf-legendmeta');
    if (legendMeta) {
      var model = legendMeta.dataset.model || '';
      legendMeta.textContent = model + ' · ' + subAgents + ' sub-agent · ' + toolCalls + ' tool calls';
    }

    root.querySelectorAll('.stat-tile').forEach(function (tile) {
      var label = tile.querySelector('.stat-label');
      var val = tile.querySelector('.stat-val');
      if (!label || !val) return;
      var unitEl = val.querySelector('.stat-unit');
      var text;
      switch (label.textContent) {
        case 'wall time': text = secs(wall); break;
        case 'spans': text = String(spanCount); break;
        case 'tool calls': text = String(toolCalls); break;
        default: return; // 'tokens' (run-header figure, not in span events) and 'avg first token' (an average over the whole span set): see wireLive doc above.
      }
      if (unitEl && val.firstChild) val.firstChild.textContent = text;
      else val.textContent = text;
    });

    // Time-by-category bar + legend: only present in the DOM if the initial
    // render had at least one categorized-time segment (`{{if .Categories}}`
    // in trajectory.html). A run that opens with literally zero elapsed time
    // won't have the section to update into until the next full page load —
    // an edge case left undone rather than growing the DOM shape live.
    // Drive the update off the categories the server actually reported, not a
    // fixed list: the category set is open (ADR-0009), so a hard-coded five
    // would freeze an agent's own categories at their first-render width for
    // the rest of a live run. `cat` is untrusted agent content, so it is matched
    // by walking existing elements' datasets rather than interpolated into a
    // selector (stream.go "Active content in a span output").
    var catBar = root.querySelector('[data-cat-bar]');
    if (catBar) {
      // Segments are shares of the CATEGORIZED total, matching the server's
      // initial render — dividing by the wall clock made the whole bar a
      // sub-1% sliver on any run that idled around its work. Prompt time is
      // excluded from the denominator, as it has no segment.
      var catTotal = 0;
      Object.keys(catMs).forEach(function (c) { if (c !== 'prompt') catTotal += catMs[c]; });
      catBar.querySelectorAll('.cat-seg').forEach(function (seg) {
        var ms = catMs[seg.dataset.cat] || 0;
        seg.dataset.pct = String(clamp(catTotal > 0 ? (ms / catTotal * 100) : 0));
      });
      root.querySelectorAll('.cat-legend li').forEach(function (li) {
        var ms = catMs[li.dataset.cat] || 0;
        var legendDur = li.querySelector('.cat-dur');
        if (legendDur && ms > 0) legendDur.textContent = secs(ms) + 's';
      });
      layoutCategoryBar(root);
    }
  }

  // Append one activity-stream turn for a live span, mirroring the server's
  // "stream-row" template (trajectory.html) closely enough for visual and
  // interactive parity: role marker, tool/reason chip, collapsible detail
  // (inline body, lazy-loaded spilled output, or a produced-artifact card),
  // a working reaction cluster, and (if signed in) the comment-anchor button.
  // Nested under its sub-agent parent's `.subagent-children` when that parent
  // is already on the page; appended at top level otherwise (a child whose
  // parent hasn't streamed in yet — the waterfall still places it correctly
  // via depth/indent, so nothing is lost, just not re-nested here).
  //
  // Every field taken from `span` is untrusted agent content (stream.go
  // "Active content in a span output"), so this builds elements and sets
  // textContent throughout — never innerHTML with span data.
  function appendStreamRow(stream, span, runID, canWrite, commentsHandle) {
    var role = 'reason', openByDefault = false;
    if (span.tool === 'sub-agent') { role = 'sub-agent'; openByDefault = true; }
    else if (span.tool) { role = 'tool'; openByDefault = span.category === 'exec' || span.category === 'write'; }

    var turn = document.createElement('div');
    turn.className = 'turn turn-' + role;
    turn.dataset.turnrow = span.span_id;
    turn.dataset.durMs = String(span.duration_ms || 0);
    turn.dataset.tokens = String(span.token_count || 0);
    if (span.ttft_ms !== null && span.ttft_ms !== undefined) turn.dataset.ttftMs = String(span.ttft_ms);
    turn.dataset.parentSpanId = span.parent_span_id || '';
    turn.dataset.trajrow = '';

    var rail = document.createElement('div'); rail.className = 'turn-rail';
    var marker = document.createElement('span');
    marker.className = 'marker marker-' + role;
    marker.dataset.cat = span.category;
    marker.setAttribute('aria-hidden', 'true');
    rail.appendChild(marker);

    var body = document.createElement('div'); body.className = 'turn-body';
    var details = document.createElement('details'); details.className = 'turn-collapse';
    if (openByDefault) details.open = true;
    details.dataset.trajhead = '';

    var summary = document.createElement('summary'); summary.className = 'turn-summary';
    if (span.tool) {
      var chip = document.createElement('span'); chip.className = 'tool-chip'; chip.dataset.tool = span.tool; chip.textContent = span.tool;
      summary.appendChild(chip);
    } else if (span.category === 'reason') {
      var reasonChip = document.createElement('span'); reasonChip.className = 'chip chip-reason'; reasonChip.textContent = 'reason';
      summary.appendChild(reasonChip);
    } else {
      // Toolless, but not category `reason` — possible only because the set is
      // open (ADR-0009). Name the actual category, or the chip contradicts the
      // waterfall bar and legend entry for this same span. `span.category` is
      // untrusted agent content, so it goes in by textContent/dataset.
      var catChip = document.createElement('span'); catChip.className = 'chip chip-cat';
      catChip.dataset.cat = span.category || '';
      var catSwatch = document.createElement('span'); catSwatch.className = 'swatch';
      catSwatch.setAttribute('aria-hidden', 'true');
      catChip.appendChild(catSwatch);
      catChip.appendChild(document.createTextNode(span.category || ''));
      summary.appendChild(catChip);
    }
    var nameEl = document.createElement('span'); nameEl.className = 'turn-name'; nameEl.textContent = span.name || span.span_id;
    summary.appendChild(nameEl);
    var metaEl = document.createElement('span'); metaEl.className = 'turn-meta';
    metaEl.textContent = usageMeta(span.token_count || 0, span.ttft_ms, '· ' + secs(span.duration_ms) + 's');
    summary.appendChild(metaEl);
    details.appendChild(summary);

    var detail = document.createElement('div'); detail.className = 'turn-detail';
    // args first, mirroring the server's "stream-row" template ordering. Same
    // "empty object is nothing" rule as formatSpanArgs in trajectory_view.go —
    // agents routinely send `{}` on spans that take no arguments, and a
    // labelled empty block on every one of them is pure noise.
    var argsText = formatArgs(span.args);
    if (argsText) {
      var argStrip = document.createElement('div'); argStrip.className = 'output-strip'; argStrip.textContent = 'args';
      var argPre = document.createElement('pre'); argPre.className = 'args-pre'; argPre.textContent = argsText;
      detail.appendChild(argStrip); detail.appendChild(argPre);
    }
    if (span.output_ref) {
      var strip = document.createElement('div'); strip.className = 'output-strip'; strip.textContent = 'stdout · truncated';
      var pre = document.createElement('pre'); pre.className = 'output-pre';
      pre.dataset.outputUrl = '/v1/runs/' + encodeURIComponent(runID) + '/spans/' + encodeURIComponent(span.span_id) + '/output';
      var loadBtn = document.createElement('button'); loadBtn.type = 'button'; loadBtn.className = 'output-load'; loadBtn.dataset.outputLoad = '';
      loadBtn.textContent = 'Load output ↧';
      pre.appendChild(loadBtn);
      detail.appendChild(strip); detail.appendChild(pre);
    } else if (span.output) {
      var strip2 = document.createElement('div'); strip2.className = 'output-strip'; strip2.textContent = 'stdout';
      var pre2 = document.createElement('pre'); pre2.className = 'output-pre'; pre2.textContent = span.output;
      detail.appendChild(strip2); detail.appendChild(pre2);
    }
    if (span.produced_artifact_ids && span.produced_artifact_ids.length) {
      var pid = span.produced_artifact_ids[0];
      var card = document.createElement('a'); card.className = 'artifact-card'; card.href = '/' + encodeURIComponent(pid);
      var achip = document.createElement('span'); achip.className = 'artifact-chip'; achip.textContent = 'MD';
      var ameta = document.createElement('span'); ameta.className = 'artifact-meta';
      var aname = document.createElement('span'); aname.className = 'artifact-name'; aname.textContent = span.name || pid;
      var anote = document.createElement('span'); anote.className = 'artifact-note'; anote.textContent = 'artifact produced by this run — opens the markdown share ↗';
      ameta.appendChild(aname); ameta.appendChild(anote);
      var abadge = document.createElement('span'); abadge.className = 'badge badge-shared'; abadge.textContent = 'SHARED';
      card.appendChild(achip); card.appendChild(ameta); card.appendChild(abadge);
      detail.appendChild(card);
    }
    var childrenBox = null;
    if (role === 'sub-agent') {
      childrenBox = document.createElement('div'); childrenBox.className = 'subagent-children';
      detail.appendChild(childrenBox);
      // A child can stream in before its sub-agent parent (arrival order isn't
      // guaranteed) — reparent any such orphans, previously appended at top
      // level, into this container now that it exists, in their original
      // arrival order.
      stream.querySelectorAll('.turn[data-parent-span-id="' + cssEsc(span.span_id) + '"]').forEach(function (orphan) {
        childrenBox.appendChild(orphan);
      });
      metaEl.textContent = usageMeta(span.token_count || 0, span.ttft_ms, '· ' + childrenBox.querySelectorAll(':scope > .turn').length + ' tools · ' + secs(span.duration_ms) + 's');
    }
    // Nothing to reveal at all — same empty state the server renders, so a
    // live-appended thin span and a reloaded one read identically.
    if (!detail.firstChild) {
      var empty = document.createElement('p'); empty.className = 'detail-empty';
      empty.appendChild(document.createTextNode('No output captured for this span — the run sent a name and a duration only. Populate '));
      var codeEl = document.createElement('code'); codeEl.textContent = 'output';
      empty.appendChild(codeEl);
      empty.appendChild(document.createTextNode(' when ingesting to show the turn’s reasoning or stdout here.'));
      detail.appendChild(empty);
    }
    details.appendChild(detail);
    body.appendChild(details);

    var actions = document.createElement('div'); actions.className = 'turn-actions';
    var anchorType = span.tool ? 'trajectory_toolcall' : 'trajectory_turn';
    actions.appendChild(buildReactionCluster(anchorType, span.span_id, 'Reactions on ' + (span.name || span.span_id)));
    // Rendered regardless of canWrite, matching the server-rendered "stream-row"
    // template: a signed-out click still routes to /login?next= (wired below via
    // commentsHandle), rather than the button silently being absent (#58).
    var commentBtn = document.createElement('button'); commentBtn.type = 'button'; commentBtn.className = 'comment-anchor-btn';
    commentBtn.dataset.commentSpan = span.span_id;
    commentBtn.dataset.commentName = span.name || '';
    commentBtn.setAttribute('aria-label', 'Comment on ' + (span.name || span.span_id));
    commentBtn.textContent = '💬 comment';
    actions.appendChild(commentBtn);
    body.appendChild(actions);

    turn.appendChild(rail); turn.appendChild(body);
    wireLazyOutput(turn);
    wireReactions(turn, runID, canWrite);
    commentsHandle.wireCommentButtons(turn);

    var parent = span.parent_span_id ? stream.querySelector('.turn[data-turnrow="' + cssEsc(span.parent_span_id) + '"]') : null;
    var container = parent ? parent.querySelector('.subagent-children') : null;
    // A sub-agent parent rendered with no children yet (`{{if .Children}}` was
    // false at page load, or it was itself a live-appended row with none so
    // far) has no `.subagent-children` box on the page — create it now rather
    // than falling back to top-level placement.
    if (parent && !container && parent.classList.contains('turn-sub-agent')) {
      var parentDetail = parent.querySelector('.turn-detail');
      if (parentDetail) {
        container = document.createElement('div');
        container.className = 'subagent-children';
        parentDetail.appendChild(container);
      }
    }
    if (container) container.appendChild(turn);
    else stream.appendChild(turn);

    // A sub-agent parent's meta line ("· N tools · Xs") is only knowable once
    // its children have streamed in — recompute it now that this one landed,
    // from the parent's own data-dur-ms / data-tokens / data-ttft-ms (set by
    // the server template and by this function alike) rather than re-parsing
    // rendered text.
    if (parent && container && parent.classList.contains('turn-sub-agent')) {
      var pMeta = parent.querySelector('.turn-summary .turn-meta');
      if (pMeta) {
        var count = container.querySelectorAll(':scope > .turn').length;
        var pTtftRaw = parent.dataset.ttftMs;
        var pTtft = (pTtftRaw === undefined || pTtftRaw === '') ? null : Number(pTtftRaw);
        pMeta.textContent = usageMeta(num(parent.dataset.tokens), pTtft, '· ' + count + ' tools · ' + secs(num(parent.dataset.durMs)) + 's');
      }
    }
  }

  // Zero-pill reaction cluster for a freshly-appended live row, matching the
  // server's "reaction-cluster" template shape so wireReactions (already
  // scanning `[data-react-cluster]`) treats it identically to a server-
  // rendered one.
  function buildReactionCluster(anchorType, spanID, label) {
    var cluster = document.createElement('div');
    cluster.className = 'react-cluster';
    cluster.setAttribute('role', 'group');
    cluster.setAttribute('aria-label', label);
    cluster.dataset.reactCluster = '';
    cluster.dataset.anchorType = anchorType;
    if (spanID) cluster.dataset.spanId = spanID;
    var add = document.createElement('button');
    add.type = 'button'; add.className = 'react-add'; add.dataset.reactAdd = '';
    add.setAttribute('aria-label', 'Add a reaction');
    add.setAttribute('aria-haspopup', 'true');
    add.textContent = '＋';
    cluster.appendChild(add);
    return cluster;
  }

  function appendWaterfallRow(wfRows, span, runID) {
    var li = document.createElement('li');
    var btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'wf-row' + (span.depth > 0 ? ' wf-child' : '') + (span.tool === 'sub-agent' ? ' wf-subagent' : '');
    btn.dataset.spanjump = span.span_id;
    btn.setAttribute('aria-label', (span.name || span.span_id) + ' — ' + span.category + ', ' + secs(span.duration_ms) + 's');

    var label = document.createElement('span');
    label.className = 'wf-label';
    var sw = document.createElement('span');
    sw.className = 'swatch';
    sw.dataset.cat = span.category;
    label.appendChild(sw);
    if (span.depth > 0) { var br = document.createElement('span'); br.className = 'wf-branch'; br.textContent = '└'; label.appendChild(br); }
    if (span.tool) { var tc = document.createElement('span'); tc.className = 'tool-chip'; tc.dataset.tool = span.tool; tc.textContent = span.tool; label.appendChild(tc); }
    var nm = document.createElement('span'); nm.className = 'wf-name'; nm.textContent = span.name || span.span_id; label.appendChild(nm);

    var track = document.createElement('span'); track.className = 'wf-track';
    var bar = document.createElement('span'); bar.className = 'wf-bar'; bar.dataset.cat = span.category;
    bar.dataset.startMs = String(span.start_offset_ms || 0);
    bar.dataset.durMs = String(span.duration_ms || 0);
    var dur = document.createElement('span'); dur.className = 'wf-dur'; dur.textContent = secs(span.duration_ms) + 's';
    bar.appendChild(dur); track.appendChild(bar);

    btn.appendChild(label); btn.appendChild(track); li.appendChild(btn);
    btn.addEventListener('click', function () { jumpToSpan(span.span_id, document); });
    wfRows.appendChild(li);
    ensureLegendEntry(span.category);
  }

  // The waterfall legend is server-rendered from the categories the run had at
  // page load. The category set is open (ADR-0009), so a live run can introduce
  // one the legend has never seen — add it here, or its bar would be the only
  // colored thing on the page with nothing explaining it (SPEC-0004 "Category is
  // not color-only"). `cat` is untrusted agent content: it goes in via
  // textContent/dataset, never innerHTML or a selector string.
  function ensureLegendEntry(cat) {
    if (!cat) return;
    var legend = document.querySelector('[data-wf-legend]');
    if (!legend) return;
    var present = false;
    legend.querySelectorAll('li').forEach(function (li) { if (li.dataset.cat === cat) present = true; });
    if (present) return;
    var li = document.createElement('li');
    li.dataset.cat = cat;
    var sw = document.createElement('span');
    sw.className = 'swatch';
    sw.setAttribute('aria-hidden', 'true');
    li.appendChild(sw);
    li.appendChild(document.createTextNode(cat));
    legend.appendChild(li);
  }

  function secs(ms) { return (Math.round((ms || 0) / 100) / 10).toFixed(1); }

  // Pretty-print a live span's `args` for display, returning '' when there is
  // nothing worth showing — the client-side twin of formatSpanArgs in
  // trajectory_view.go, and deliberately the same rules: absent, null, and
  // empty object/array all render nothing. The value arrives already parsed
  // (the SSE payload is JSON), so this re-serializes rather than re-indenting
  // text. Only ever written back out via textContent, never innerHTML.
  function formatArgs(args) {
    if (args === null || args === undefined) return '';
    if (typeof args === 'object' && Object.keys(args).length === 0) return '';
    try { return JSON.stringify(args, null, 2); } catch (e) { return ''; }
  }

  // ---- Init --------------------------------------------------------------
  function init() {
    var root = document;
    var wf = root.querySelector('.waterfall');
    if (!wf) return;
    var runID = wf.dataset.runId;
    var canWrite = !!root.querySelector('[data-comment-form]');
    layoutWaterfall(root);
    layoutRuler(root);
    layoutCategoryBar(root);
    paintCategoryColors(root);
    wireWaterfallJumps(root);
    wireTimeline(root);
    wireReactions(root, runID, canWrite);
    var commentsHandle = wireComments(root, runID, canWrite);
    wireLazyOutput(root);
    wireLive(root, canWrite, commentsHandle);
    window.addEventListener('resize', function () { layoutWaterfall(root); });
  }

  if (typeof document === 'undefined') return; // node test harness: exports only, no init
  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', init);
  else init();
})();

// ---- Usage formatting (exported for the node unit test) ---------------------
// The client-side twins of formatTokens and the usage suffix in
// trajectory_view.go, lifted out of the IIFE beside the other pure helpers so
// trajectory_js_test.js can exercise them. The in-page code calls the same
// functions (function declarations hoist above the IIFE), so the test pins the
// exact behaviour the viewer runs.

// Compact token figures (48100 → "48.1k", 900 → "900").
function fmtTokens(n) {
  n = n || 0;
  if (n < 1000) return String(n);
  return (Math.round(n / 100) / 10).toFixed(1) + 'k';
}

// The usage suffix every stream row's meta line carries: per-turn tokens and
// time-to-first-token, mirroring streamRowFor in trajectory_view.go. ttftMs
// is null when the span reported no time-to-first-token.
function usageMeta(tokens, ttftMs, base) {
  var m = base;
  if (tokens > 0) m += ' · ' + fmtTokens(tokens) + ' tok';
  if (ttftMs !== null && ttftMs !== undefined) m += ' · ttft ' + ttftMs + 'ms';
  return m;
}

// ---- Pure anchor math (exported for the node unit test) --------------------
// These are the DOM-free core of the scrubber's row↔time map, lifted out of
// the IIFE so trajectory_js_test.js can exercise them over synthetic row
// lists. The in-page code calls the same functions, so the test pins the exact
// behaviour the viewer runs.

// One row's anchor time on the collapsed axis from its raw geometry: the
// span's START, the point its row marks in reading order. See the long comment
// over anchorTime inside the IIFE for why start (not midpoint) — a sub-agent
// parent precedes its children in depth-first order, so a start anchor sorts
// it before them and the row sequence stays monotone. Rows with no posMs
// anchor to null.
function anchorTimeFor(posMs) {
  return (posMs === null || posMs === undefined) ? null : posMs;
}

// The monotone non-decreasing envelope over a list of raw anchor times (nulls
// pass through and do not advance the carrier). See the comment over
// monotoneAnchors inside the IIFE for the overlap case this resolves.
function envelopeAnchors(anchors) {
  var out = new Array(anchors.length);
  var carry = null;
  for (var i = 0; i < anchors.length; i++) {
    var t = anchors[i];
    if (t !== null && t !== undefined) {
      carry = (carry === null) ? t : Math.max(carry, t);
      out[i] = carry;
    } else {
      out[i] = null;
    }
  }
  return out;
}

// ---- Pure axis math (exported for the node unit test) ----------------------
// The time↔pixel conversions, over the collapsed TRACK axis. `axisW` is the
// axis at the current zoom, `viewW` the slice of it on screen, `scrollLeft` the
// pan. Every caller in the viewer routes through these three functions, which
// is what guarantees the box, the ruler, the drag, the keyboard scrub and
// syncPan's forward map all describe the same window (#61).

// The box geometry: `frac` is how much of the axis fits on screen (its width),
// `at` how much of its travel is used up (its position). `at * (1 - frac)`
// reduces to scrollLeft / axisW — the window's left edge as a fraction of the
// run — which is what layoutRuler labels.
function viewportGeom(axisW, viewW, scrollLeft) {
  var w = Math.max(axisW, 1);
  var v = Math.min(Math.max(viewW, 1), w);
  var travel = w - v;
  var at = travel > 0 ? scrollLeft / travel : 0;
  return { frac: v / w, at: Math.min(Math.max(at, 0), 1) };
}

// The scrollLeft that centres time `t` in the visible window. Note it divides
// into axisW, never scrollWidth: the label column is not part of the axis.
function timeToScrollLeft(t, total, axisW, viewW) {
  return (t / Math.max(total, 1)) * Math.max(axisW, 1) - Math.min(viewW, axisW) / 2;
}

// The exact inverse: the time sitting at the centre of the window at a given
// scrollLeft. timeToScrollLeft and this must round-trip, or the pointer drag
// (which goes scrollLeft → time → scrollTop → syncPan → scrollLeft) walks.
function centreTimeForScrollLeft(scrollLeft, total, axisW, viewW) {
  var w = Math.max(axisW, 1);
  return ((scrollLeft + Math.min(viewW, w) / 2) / w) * Math.max(total, 1);
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = {
    anchorTimeFor: anchorTimeFor,
    envelopeAnchors: envelopeAnchors,
    viewportGeom: viewportGeom,
    timeToScrollLeft: timeToScrollLeft,
    centreTimeForScrollLeft: centreTimeForScrollLeft,
    fmtTokens: fmtTokens,
    usageMeta: usageMeta,
  };
}
