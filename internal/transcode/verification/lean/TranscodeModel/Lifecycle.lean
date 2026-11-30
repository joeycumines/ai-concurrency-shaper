namespace TranscodeModel

inductive Input where
  | start
  | text
  | reasoning
  | toolStart
  | toolDelta
  | blockEnd
  | finish
  | usage
  | success
  | error
  | eof
  | afterTerminal
  deriving Repr, DecidableEq

inductive Terminal where
  | none
  | success
  | error
  deriving Repr, DecidableEq

inductive BlockKind where
  | none
  | text
  | reasoning
  | tool
  deriving Repr, DecidableEq

structure State where
  started   : Bool := false
  openBlock : BlockKind := .none
  terminal  : Terminal := .none
  events    : Nat := 0
  maxEvents : Nat := 12
  deriving Repr, DecidableEq

/-- Total, deterministic stream lifecycle step matching internal/transcode/verification/lifecycle.go. -/
def step (s : State) (i : Input) : State :=
  match s.terminal with
  | .success => s
  | .error => s
  | .none =>
    if s.events >= s.maxEvents then
      { s with terminal := .error }
    else
      let s1 := { s with events := s.events + 1 }
      match i with
      | .start =>
        if s1.started then { s1 with terminal := .error }
        else { s1 with started := true }
      | .text =>
        if !s1.started then { s1 with terminal := .error }
        else { s1 with openBlock := .text }
      | .reasoning =>
        if !s1.started then { s1 with terminal := .error }
        else { s1 with openBlock := .reasoning }
      | .toolStart =>
        if !s1.started then { s1 with terminal := .error }
        else { s1 with openBlock := .tool }
      | .toolDelta =>
        if s1.openBlock != .tool then { s1 with terminal := .error }
        else s1
      | .blockEnd =>
        if s1.openBlock == .none then { s1 with terminal := .error }
        else { s1 with openBlock := .none }
      | .finish =>
        if !s1.started || s1.openBlock != .none then { s1 with terminal := .error }
        else s1
      | .usage =>
        if !s1.started then { s1 with terminal := .error }
        else s1
      | .success =>
        if !s1.started || s1.openBlock != .none then { s1 with terminal := .error }
        else { s1 with terminal := .success }
      | .error =>
        { s1 with terminal := .error }
      | .eof =>
        if !s1.started || s1.openBlock != .none then { s1 with terminal := .error }
        else { s1 with terminal := .success }
      | .afterTerminal =>
        { s1 with terminal := .error }

def run (s : State) (xs : List Input) : State :=
  xs.foldl step s

/-- Chunk invariance: stream output is a homomorphism over input list concatenation. -/
theorem chunk_invariance (s : State) (xs ys : List Input) :
    run s (xs ++ ys) = run (run s xs) ys := by
  simp [run, List.foldl_append]

/-- Once any terminal is latched, subsequent inputs cannot change the terminal. -/
theorem terminal_monotonic (s : State) (i : Input) (h : s.terminal ≠ .none) :
    (step s i).terminal = s.terminal := by
  cases ht : s.terminal with
  | none => exact absurd ht h
  | success => simp [step, ht]
  | error => simp [step, ht]

/-- A failed stream can never transition to success on any single step. -/
theorem no_success_after_error (s : State) (i : Input) (h : s.terminal = .error) :
    (step s i).terminal = .error := by
  simp [step, h]

/-- Inductive lift: a failed stream stays failed across any suffix of inputs. -/
theorem run_no_success_after_error (xs : List Input) :
    ∀ s : State, s.terminal = .error → (run s xs).terminal = .error := by
  induction xs with
  | nil =>
    intro s h
    exact h
  | cons x rest ih =>
    intro s h
    exact ih (step s x) (no_success_after_error s x h)

/-- No single transition can latch success while a content block is open. -/
theorem no_success_while_block_open (s : State) (i : Input)
    (hopen : s.openBlock ≠ .none) (hnone : s.terminal = .none) :
    (step s i).terminal ≠ .success := by
  unfold step
  rw [hnone]
  by_cases hcap : s.events >= s.maxEvents
  · simp [hcap]
  · simp only [hcap, ↓reduceIte]
    have hne : (s.openBlock != .none) = true := by
      cases hob : s.openBlock with
      | none => exact absurd hob hopen
      | text => rfl
      | reasoning => rfl
      | tool => rfl
    cases i <;> simp [hne] <;> split <;> simp

end TranscodeModel
