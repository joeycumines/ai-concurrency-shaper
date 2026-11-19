// Finite abstract model of the transcode stream lifecycle, mirroring
// internal/transcode/verification/lifecycle.go. This is a test-only spec:
// nothing in the proxy request path imports or executes it.
//
// Exhaustive check (quint 0.33.1, TLC backend, system dependency):
//   quint verify --backend tlc --step=stepAction --invariant=InvGuardTotality,InvGuardDeterminism,InvClosedOpened,InvOneOpen,InvNoSuccessOpen,InvOneTerminal,InvOrdinalsDense,InvOrdinalsCanonical,InvZeroArgSynthesis,InvWithinBudget,InvActiveOpenAgree,InvTerminalCount lifecycle.qnt
//
// Every quantifier ranges over an explicitly finite set: TLC cannot enumerate
// Nat or Int. The counters are Int but are never quantified over; their bounds
// are proved by InvWithinBudget.
module lifecycle {

  val Blocks = Set(0, 1, 2)
  val Inputs = Set("start", "text", "reasoning", "tool_start", "tool_delta",
    "block_end", "finish", "usage", "success", "error", "eof", "after_terminal")
  val MaxEvents = 12
  val MaxBlocks = 3
  val MaxToolCalls = 2
  val MaxStateEntries = 8
  val MaxSemantic = 8

  var s: State

  type State = {
    started: bool,
    open: Set[int],
    opened: Set[int],
    closed: Set[int],
    toolblks: Set[int],
    active: int,               // -1 when no block is open
    activeKind: str,           // none | text | reasoning | tool
    nextBlock: int,
    terminal: str,             // none | success | error
    terminalsEmitted: int,
    deferredFinish: bool,
    deferredUsage: bool,
    ord0: int, ord1: int, ord2: int,
    arg0: int, arg1: int, arg2: int,
    nextToolOrdinal: int,
    events: int, parts: int, toolCalls: int, stateEntries: int, semantic: int,
    lastInput: str,            // ghost: input of the last step, for ITF replay
    lastOut: Set[str],         // ghost: labels emitted by the last step
    lastClosed: int            // ghost: block index closed by the last step, -1 = none
  }

  val initState = {
    started: false,
    open: Set(), opened: Set(), closed: Set(), toolblks: Set(),
    active: -1, activeKind: "none", nextBlock: 0,
    terminal: "none", terminalsEmitted: 0,
    deferredFinish: false, deferredUsage: false,
    ord0: 0, ord1: 0, ord2: 0, arg0: 0, arg1: 0, arg2: 0,
    nextToolOrdinal: 0,
    events: 0, parts: 0, toolCalls: 0, stateEntries: 0, semantic: 0,
    lastInput: "start", lastOut: Set(), lastClosed: -1
  }

  val rejectTransition = { lastInput: "start", lastOut: Set("reject"), lastClosed: -1 }

  def ord(s: State, b: int): int = {
    if (b == 0) s.ord0 else if (b == 1) s.ord1 else s.ord2
  }
  def args(s: State, b: int): int = {
    if (b == 0) s.arg0 else if (b == 1) s.arg1 else s.arg2
  }
  def withOrd(s: State, b: int, value: int): State = {
    if (b == 0) s.with("ord0", value) else if (b == 1) s.with("ord1", value) else s.with("ord2", value)
  }
  def withArg(s: State, b: int, value: int): State = {
    if (b == 0) s.with("arg0", value) else if (b == 1) s.with("arg1", value) else s.with("arg2", value)
  }

  def canCharge(s: State, e: int, p: int, t: int, se: int, sm: int): bool =
    s.events + e <= MaxEvents and s.parts + p <= MaxBlocks and
      s.toolCalls + t <= MaxToolCalls and s.stateEntries + se <= MaxStateEntries and
      s.semantic + sm <= MaxSemantic

  def isContentStart(i: str): bool =
    i == "text" or i == "reasoning" or i == "tool_start"
  def isDelta(i: str): bool =
    i == "text" or i == "reasoning" or i == "tool_delta"
  def kindOf(i: str): str = {
    if (i == "text") "text"
    else if (i == "reasoning") "reasoning"
    else if (i == "tool_start") "tool"
    else "none"
  }
  def deltaCompatible(i: str, openKind: str): bool = {
    (i == "text" and openKind == "text") or
      (i == "reasoning" and openKind == "reasoning") or
      (i == "tool_delta" and openKind == "tool")
  }

  // ---- Guards: one per production transition rule -------------------------
  def gStart(s: State, i: str): bool =
    i == "start" and not(s.started) and s.terminal == "none" and canCharge(s, 1, 0, 0, 1, 0)

  def gOpenBlock(s: State, i: str): bool = {
    val extra = if (i == "tool_start") 1 else 0
    isContentStart(i) and s.started and s.terminal == "none" and
      s.active == -1 and s.nextBlock < MaxBlocks and
      canCharge(s, 1, 1, extra, 2 + extra, 0)
  }

  def gSwitchBlock(s: State, i: str): bool = {
    val extra = if (i == "tool_start") 1 else 0
    isContentStart(i) and s.started and s.terminal == "none" and
      s.active >= 0 and kindOf(i) != s.activeKind and s.nextBlock < MaxBlocks and
      canCharge(s, 1, 1, extra, 2 + extra, 0)
  }

  def gDeltaSameBlock(s: State, i: str): bool =
    isDelta(i) and s.started and s.terminal == "none" and s.active >= 0 and
      deltaCompatible(i, s.activeKind) and canCharge(s, 1, 0, 0, 0, 1)

  def gBlockEnd(s: State, i: str): bool =
    i == "block_end" and s.started and s.terminal == "none" and
      s.active >= 0 and canCharge(s, 1, 0, 0, 0, 0)

  def gDeferFinish(s: State, i: str): bool =
    i == "finish" and s.started and s.terminal == "none" and canCharge(s, 1, 0, 0, 0, 0)

  def gDeferUsage(s: State, i: str): bool =
    i == "usage" and s.started and s.terminal == "none" and canCharge(s, 1, 0, 0, 0, 0)

  def gEofRelease(s: State, i: str): bool =
    i == "eof" and s.started and s.terminal == "none" and s.active < 0 and
      s.deferredFinish and canCharge(s, 1, 0, 0, 0, 0)

  def gExplicitSuccess(s: State, i: str): bool =
    i == "success" and s.started and s.terminal == "none" and
      s.active < 0 and canCharge(s, 1, 0, 0, 0, 0)

  def gErrorTerminal(s: State, i: str): bool =
    i == "error" and s.terminal == "none"

  def gAfterTerminalReject(s: State, i: str): bool =
    s.terminal != "none"

  def gBeforeStartReject(s: State, i: str): bool =
    not(s.started) and i != "start" and i != "error" and s.terminal == "none"

  // The fallback reject rule makes the relation total, exactly as Go's
  // fallbackGuard does; counting it here keeps the totality check honest
  // (it fails if the fallback is ever removed).
  def gFallback(s: State, i: str): bool =
    not(guardCountPrimary(s, i) >= 1)

  def guardCountPrimary(s: State, i: str): int =
    (if (gStart(s, i)) 1 else 0) + (if (gOpenBlock(s, i)) 1 else 0) +
      (if (gSwitchBlock(s, i)) 1 else 0) + (if (gDeltaSameBlock(s, i)) 1 else 0) +
      (if (gBlockEnd(s, i)) 1 else 0) + (if (gDeferFinish(s, i)) 1 else 0) +
      (if (gDeferUsage(s, i)) 1 else 0) + (if (gEofRelease(s, i)) 1 else 0) +
      (if (gExplicitSuccess(s, i)) 1 else 0) + (if (gErrorTerminal(s, i)) 1 else 0) +
      (if (gAfterTerminalReject(s, i)) 1 else 0) + (if (gBeforeStartReject(s, i)) 1 else 0)

  def guardCount(s: State, i: str): int =
    guardCountPrimary(s, i) + (if (gFallback(s, i)) 1 else 0)

  // ---- Updates: mirrored one-for-one from lifecycle.go --------------------
  def applyStart(s: State, i: str): State = s.with("started", true).with("events", s.events + 1)
    .with("stateEntries", s.stateEntries + 1).with("lastInput", i).with("lastOut", Set("start")).with("lastClosed", -1)

  def openBlockAt(s: State, i: str, base: Set[str]): State = {
    val b = s.nextBlock
    val isTool = i == "tool_start"
    val opened = s.with("nextBlock", b + 1).with("opened", s.opened.union(Set(b)))
      .with("open", s.open.union(Set(b))).with("active", b).with("activeKind", kindOf(i))
      .with("parts", s.parts + 1).with("stateEntries", s.stateEntries + 2)
      .with("events", s.events + 1).with("lastInput", i).with("lastClosed", -1)
    if (isTool) {
      opened.with("toolblks", opened.toolblks.union(Set(b)))
        .with("ord0", if (b == 0) opened.nextToolOrdinal else opened.ord0)
        .with("ord1", if (b == 1) opened.nextToolOrdinal else opened.ord1)
        .with("ord2", if (b == 2) opened.nextToolOrdinal else opened.ord2)
        .with("arg0", if (b == 0) 0 else opened.arg0)
        .with("arg1", if (b == 1) 0 else opened.arg1)
        .with("arg2", if (b == 2) 0 else opened.arg2)
        .with("nextToolOrdinal", opened.nextToolOrdinal + 1)
        .with("toolCalls", opened.toolCalls + 1).with("stateEntries", opened.stateEntries + 1)
        .with("lastOut", base.union(Set("tool_start")))
    } else {
      opened.with("lastOut", base.union(Set("block_start")))
    }
  }

  def applyOpenBlock(s: State, i: str): State = openBlockAt(s, i, Set())

  def applySwitchBlock(s: State, i: str): State = {
    val old = s.active
    val closedBase = s.with("open", s.open.exclude(Set(old))).with("closed", s.closed.union(Set(old)))
    val emitsEmpty = s.activeKind == "tool" and args(s, old) == 0
    val base = if (emitsEmpty) Set("tool_delta_empty", "block_end") else Set("block_end")
    openBlockAt(closedBase, i, base).with("lastClosed", old)
  }

  def applyDeltaSameBlock(s: State, i: str): State = {
    val bumped = s.with("events", s.events + 1).with("semantic", s.semantic + 1)
      .with("lastInput", i).with("lastOut", Set("delta")).with("lastClosed", -1)
    if (i == "tool_delta") withArg(bumped, bumped.active, args(bumped, bumped.active) + 1) else bumped
  }

  def applyBlockEnd(s: State, i: str): State = {
    val old = s.active
    val emitsEmpty = s.activeKind == "tool" and args(s, old) == 0
    s.with("open", s.open.exclude(Set(old))).with("closed", s.closed.union(Set(old)))
      .with("active", -1).with("activeKind", "none").with("events", s.events + 1)
      .with("lastInput", i).with("lastOut", if (emitsEmpty) Set("tool_delta_empty", "block_end") else Set("block_end"))
      .with("lastClosed", old)
  }

  def applyDeferFinish(s: State, i: str): State = s.with("deferredFinish", true)
    .with("events", s.events + 1).with("lastInput", i).with("lastOut", Set("deferred")).with("lastClosed", -1)
  def applyDeferUsage(s: State, i: str): State = s.with("deferredUsage", true)
    .with("events", s.events + 1).with("lastInput", i).with("lastOut", Set("deferred")).with("lastClosed", -1)

  def applyEofRelease(s: State, i: str): State = s.with("terminal", "success")
    .with("terminalsEmitted", s.terminalsEmitted + 1).with("events", s.events + 1)
    .with("lastInput", i).with("lastOut", Set("success")).with("lastClosed", -1)

  def applyExplicitSuccess(s: State, i: str): State = s.with("terminal", "success")
    .with("terminalsEmitted", s.terminalsEmitted + 1).with("events", s.events + 1)
    .with("lastInput", i).with("lastOut", Set("success")).with("lastClosed", -1)

  def applyErrorTerminal(s: State, i: str): State = {
    // Production charges addEvent before every event; an exhausted budget
    // still latches an error terminal (as a budget error), so charge only
    // when the budget allows, exactly as the corrected Go rule does.
    val charged = if (canCharge(s, 1, 0, 0, 0, 0)) s.with("events", s.events + 1) else s
    charged.with("terminal", "error").with("terminalsEmitted", charged.terminalsEmitted + 1)
      .with("lastInput", i).with("lastOut", Set("error")).with("lastClosed", -1)
  }

  def applyReject(s: State, i: str): State = s.with("lastInput", i).with("lastOut", Set("reject")).with("lastClosed", -1)

  def stepFor(s: State, i: str): State = {
    if (gStart(s, i)) applyStart(s, i)
    else if (gOpenBlock(s, i)) applyOpenBlock(s, i)
    else if (gSwitchBlock(s, i)) applySwitchBlock(s, i)
    else if (gDeltaSameBlock(s, i)) applyDeltaSameBlock(s, i)
    else if (gBlockEnd(s, i)) applyBlockEnd(s, i)
    else if (gDeferFinish(s, i)) applyDeferFinish(s, i)
    else if (gDeferUsage(s, i)) applyDeferUsage(s, i)
    else if (gEofRelease(s, i)) applyEofRelease(s, i)
    else if (gExplicitSuccess(s, i)) applyExplicitSuccess(s, i)
    else if (gErrorTerminal(s, i)) applyErrorTerminal(s, i)
    else if (gAfterTerminalReject(s, i)) applyReject(s, i)
    else if (gBeforeStartReject(s, i)) applyReject(s, i)
    else applyReject(s, i) // exhaustive fallback: totality cannot have a hole
  }

  action init = all { s' = initState }
  action stepAction = {
    nondet input = Inputs.oneOf()
    s' = stepFor(s, input)
  }

  // ---- Named invariants, checked exhaustively by TLC ----------------------
  val InvGuardTotality = Inputs.forall(i => guardCount(s, i) >= 1)
  val InvGuardDeterminism = Inputs.forall(i => guardCount(s, i) <= 1)
  val InvClosedOpened = s.closed.subseteq(s.opened)
  val InvOneOpen = s.open.size() <= 1
  val InvNoSuccessOpen = s.terminal != "success" or s.open.size() == 0
  val InvOneTerminal = s.terminalsEmitted <= 1
  val InvOrdinalsDense = and {
    s.nextToolOrdinal == s.toolblks.size(),
    Blocks.forall(b => not(s.toolblks.contains(b)) or (ord(s, b) >= 0 and ord(s, b) < s.toolblks.size())),
    Blocks.forall(b1 => Blocks.forall(b2 => not(s.toolblks.contains(b1) and s.toolblks.contains(b2) and b1 != b2) or ord(s, b1) != ord(s, b2)))
  }
  // Canonical-rank form: state-level strengthening that implies the Go
  // transition-level tool_ordinals_stable property.
  val InvOrdinalsCanonical = Blocks.forall(b => not(s.toolblks.contains(b)) or ord(s, b) == Blocks.filter(j => j < b).intersect(s.toolblks).size())
  val InvZeroArgSynthesis = not (
    s.lastClosed >= 0 and s.toolblks.contains(s.lastClosed) and args(s, s.lastClosed) == 0 and
      not(s.lastOut.contains("tool_delta_empty"))
  )
  val InvWithinBudget = and {
    s.events <= MaxEvents, s.parts <= MaxBlocks, s.toolCalls <= MaxToolCalls,
    s.stateEntries <= MaxStateEntries, s.semantic <= MaxSemantic
  }
  val InvActiveOpenAgree = and {
    (s.active < 0) == (s.open.size() == 0),
    (s.active >= 0) implies (s.open == Set(s.active) and s.opened.contains(s.active)),
    s.open.subseteq(s.opened)
  }
  val InvTerminalCount = (s.terminal == "none") == (s.terminalsEmitted == 0)
}
