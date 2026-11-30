namespace TranscodeModel

inductive Role where
  | system
  | developer
  | user
  | assistant
  deriving Repr, DecidableEq

structure Turn where
  role : Role
  text : String
  deriving Repr, DecidableEq

structure WireTurn where
  wireRole : String
  text     : String
  deriving Repr, DecidableEq

def encodeRole : Role → String
  | .system => "system"
  | .developer => "developer"
  | .user => "user"
  | .assistant => "assistant"

def decodeRole : String → Option Role
  | "system" => some .system
  | "developer" => some .developer
  | "user" => some .user
  | "assistant" => some .assistant
  | _ => none

def encodeTurn (t : Turn) : WireTurn :=
  { wireRole := encodeRole t.role, text := t.text }

def decodeTurn (w : WireTurn) : Option Turn :=
  match decodeRole w.wireRole with
  | some r => some { role := r, text := w.text }
  | none => none

/-- Complement law: decoding an encoded turn recovers the exact canonical turn. -/
theorem complement_roundtrip (t : Turn) : decodeTurn (encodeTurn t) = some t := by
  cases t with
  | mk r txt =>
    cases r <;> rfl

/-- Positional rendering keeps every turn in place when positionalSystem is enabled;
    otherwise system/developer turns are hoisted out of the positional list. -/
def renderPositional (positionalSystem : Bool) (xs : List Turn) : List WireTurn :=
  if positionalSystem then
    xs.map encodeTurn
  else
    (xs.filter (fun t => t.role != .system && t.role != .developer)).map encodeTurn

/-- Loss ledger records every turn displaced from its position. -/
def lossLedger (positionalSystem : Bool) (xs : List Turn) : List Turn :=
  if positionalSystem then
    []
  else
    xs.filter (fun t => t.role == .system || t.role == .developer)

/-- Append-only rendering theorem: with positionalSystem enabled, rendering an extended
    conversation strictly extends the rendered prefix. -/
theorem render_append_only (xs ys : List Turn) :
    renderPositional true (xs ++ ys) = renderPositional true xs ++ renderPositional true ys := by
  simp [renderPositional, List.map_append]

/-- Ledger emptiness theorem: when the target supports positional system turns, the
    position-loss ledger is always empty. -/
theorem ledger_empty_when_lossless (xs : List Turn) :
    lossLedger true xs = [] := by
  rfl

/-- Ledger completeness theorem: every source turn is accounted for in either
    renderPositional or lossLedger. -/
theorem ledger_completeness (positionalSystem : Bool) (xs : List Turn) :
    (renderPositional positionalSystem xs).length + (lossLedger positionalSystem xs).length = xs.length := by
  cases positionalSystem with
  | true =>
    simp [renderPositional, lossLedger]
  | false =>
    induction xs with
    | nil => simp [renderPositional, lossLedger]
    | cons t rest ih =>
      simp only [renderPositional, lossLedger, List.filter_cons, List.length_cons] at ih ⊢
      cases t.role <;> simp_all <;> omega

end TranscodeModel
