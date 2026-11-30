;; Inductive invariant proofs for the abstract transcode lifecycle.
;; Mirrors internal/transcode/verification/lifecycle.go. System dependency: z3.
;;
;;   z3 -smt2 lifecycle_invariants.smt2
;;
;; Every check must return `unsat`. The state is a datatype so one-step
;; updates are plain term substitutions; the three-block bound is concrete,
;; budget caps are parametric positive Ints (so within_budget is proved for
;; arbitrary caps, not only the abstract 12/3/2/8/8).

(declare-datatype State ((mkState
  (s-started Bool)
  (s-open0 Bool) (s-open1 Bool) (s-open2 Bool)
  (s-opened0 Bool) (s-opened1 Bool) (s-opened2 Bool)
  (s-closed0 Bool) (s-closed1 Bool) (s-closed2 Bool)
  (s-tool0 Bool) (s-tool1 Bool) (s-tool2 Bool)
  (s-active Int) (s-kind Int) (s-terminal Int)
  (s-deferredFinish Bool) (s-deferredUsage Bool)
  (s-ord0 Int) (s-ord1 Int) (s-ord2 Int)
  (s-arg0 Int) (s-arg1 Int) (s-arg2 Int)
  (s-nextBlock Int) (s-nextToolOrdinal Int)
  (s-events Int) (s-parts Int) (s-toolCalls Int)
  (s-stateEntries Int) (s-semantic Int) (s-terminals Int)
)))

(declare-const CAP_EVENTS Int) (declare-const CAP_PARTS Int)
(declare-const CAP_TOOLS Int) (declare-const CAP_ENTRIES Int)
(declare-const CAP_SEMANTIC Int)
(assert (> CAP_EVENTS 0)) (assert (> CAP_PARTS 0)) (assert (> CAP_TOOLS 0))
(assert (> CAP_ENTRIES 0)) (assert (> CAP_SEMANTIC 0))
(declare-const s State)
(declare-const input Int)

(define-fun cnt ((a Bool) (b Bool) (c Bool)) Int (+ (ite a 1 0) (ite b 1 0) (ite c 1 0)))
(define-fun openCount ((x State)) Int (cnt (s-open0 x) (s-open1 x) (s-open2 x)))
(define-fun openedCount ((x State)) Int (cnt (s-opened0 x) (s-opened1 x) (s-opened2 x)))
(define-fun toolCount ((x State)) Int (cnt (s-tool0 x) (s-tool1 x) (s-tool2 x)))
(define-fun at ((b Int) (a Bool) (c Bool) (d Bool)) Bool
  (or (and (= b 0) a) (and (= b 1) c) (and (= b 2) d)))
(define-fun openAt ((x State) (b Int)) Bool (at b (s-open0 x) (s-open1 x) (s-open2 x)))
(define-fun openedAt ((x State) (b Int)) Bool (at b (s-opened0 x) (s-opened1 x) (s-opened2 x)))
(define-fun closedAt ((x State) (b Int)) Bool (at b (s-closed0 x) (s-closed1 x) (s-closed2 x)))
(define-fun toolAt ((x State) (b Int)) Bool (at b (s-tool0 x) (s-tool1 x) (s-tool2 x)))
(define-fun argAt ((x State) (b Int)) Int
  (ite (= b 0) (s-arg0 x) (ite (= b 1) (s-arg1 x) (s-arg2 x))))
(define-fun ordAt ((x State) (b Int)) Int
  (ite (= b 0) (s-ord0 x) (ite (= b 1) (s-ord1 x) (s-ord2 x))))
(define-fun rank ((x State) (b Int)) Int
  (ite (= b 0) 0 (ite (= b 1) (ite (s-tool0 x) 1 0)
    (+ (ite (s-tool0 x) 1 0) (ite (s-tool1 x) 1 0)))))

(define-fun canCharge ((x State) (e Int) (p Int) (t Int) (se Int) (sm Int)) Bool
  (and (<= (+ (s-events x) e) CAP_EVENTS) (<= (+ (s-parts x) p) CAP_PARTS)
       (<= (+ (s-toolCalls x) t) CAP_TOOLS)
       (<= (+ (s-stateEntries x) se) CAP_ENTRIES)
       (<= (+ (s-semantic x) sm) CAP_SEMANTIC)))

(define-fun isContentStart () Bool (or (= input 1) (= input 2) (= input 3)))
(define-fun isDelta () Bool (or (= input 1) (= input 2) (= input 4)))
(define-fun kindOf () Int (ite (= input 1) 1 (ite (= input 2) 2 (ite (= input 3) 3 0))))
(define-fun deltaCompatible ((x State)) Bool
  (or (and (= input 1) (= (s-kind x) 1))
      (and (= input 2) (= (s-kind x) 2))
      (and (= input 4) (= (s-kind x) 3))))
(define-fun extra () Int (ite (= input 3) 1 0))

;; ---- Guards ---------------------------------------------------------------
(define-fun gStart ((x State)) Bool
  (and (= input 0) (not (s-started x)) (= (s-terminal x) 0) (canCharge x 1 0 0 1 0)))
(define-fun gOpenBlock ((x State)) Bool
  (and isContentStart (s-started x) (= (s-terminal x) 0)
       (= (s-active x) -1) (< (s-nextBlock x) 3)
       (canCharge x 1 1 extra (+ 2 extra) 0)))
(define-fun gSwitchBlock ((x State)) Bool
  (and isContentStart (s-started x) (= (s-terminal x) 0)
       (>= (s-active x) 0) (not (= kindOf (s-kind x))) (< (s-nextBlock x) 3)
       (canCharge x 1 1 extra (+ 2 extra) 0)))
(define-fun gDeltaSameBlock ((x State)) Bool
  (and isDelta (s-started x) (= (s-terminal x) 0) (>= (s-active x) 0)
       (deltaCompatible x) (canCharge x 1 0 0 0 1)))
(define-fun gBlockEnd ((x State)) Bool
  (and (= input 5) (s-started x) (= (s-terminal x) 0)
       (>= (s-active x) 0) (canCharge x 1 0 0 0 0)))
(define-fun gDeferFinish ((x State)) Bool
  (and (= input 6) (s-started x) (= (s-terminal x) 0) (canCharge x 1 0 0 0 0)))
(define-fun gDeferUsage ((x State)) Bool
  (and (= input 7) (s-started x) (= (s-terminal x) 0) (canCharge x 1 0 0 0 0)))
(define-fun gEofRelease ((x State)) Bool
  (and (= input 10) (s-started x) (= (s-terminal x) 0) (< (s-active x) 0)
       (s-deferredFinish x) (canCharge x 1 0 0 0 0)))
(define-fun gExplicitSuccess ((x State)) Bool
  (and (= input 8) (s-started x) (= (s-terminal x) 0)
       (< (s-active x) 0) (canCharge x 1 0 0 0 0)))
(define-fun gErrorTerminal ((x State)) Bool
  (and (= input 9) (= (s-terminal x) 0)))

;; ---- Invariant with strengthening lemmas S1-S5 ----------------------------
(define-fun S1 ((x State)) Bool
  (and (= (< (s-active x) 0) (= (openCount x) 0))
       (=> (>= (s-active x) 0)
         (and (openAt x (s-active x)) (openedAt x (s-active x))))
       (forall ((b Int)) (=> (openAt x b) (openedAt x b)))
       (forall ((b Int)) (=> (closedAt x b) (openedAt x b)))
       (=> (= (openCount x) 1)
         (and (>= (s-active x) 0) (openAt x (s-active x))))))
(define-fun S2 ((x State)) Bool
  (and (<= (s-terminals x) 1)
       (= (= (s-terminal x) 0) (= (s-terminals x) 0))
       (=> (= (s-terminal x) 1) (= (s-terminals x) 1))))
(define-fun S3 ((x State)) Bool
  (and (= (s-nextToolOrdinal x) (toolCount x))
       (forall ((b Int)) (=> (toolAt x b) (= (ordAt x b) (rank x b))))
       (=> (s-tool1 x) (= (s-ord1 x) (ite (s-tool0 x) 1 0)))
       (=> (s-tool2 x) (= (s-ord2 x) (+ (ite (s-tool0 x) 1 0) (ite (s-tool1 x) 1 0))))))
(define-fun S4 ((x State)) Bool
  (and (= (s-parts x) (openedCount x))
       (= (s-toolCalls x) (toolCount x))
       (= (s-stateEntries x)
          (+ (ite (s-started x) 1 0) (+ (* 2 (openedCount x)) (toolCount x))))))
(define-fun S5 ((x State)) Bool
  (=> (>= (s-active x) 0) (= (= (s-kind x) 3) (toolAt x (s-active x)))))
(define-fun Budget ((x State)) Bool
  (and (<= (s-events x) CAP_EVENTS) (<= (s-parts x) CAP_PARTS)
       (<= (s-toolCalls x) CAP_TOOLS) (<= (s-stateEntries x) CAP_ENTRIES)
       (<= (s-semantic x) CAP_SEMANTIC)))
(define-fun Domain ((x State)) Bool
  (and (>= (s-active x) -1) (<= (s-active x) 2)
       (>= (s-kind x) 0) (<= (s-kind x) 3)
       (>= (s-terminal x) 0) (<= (s-terminal x) 2)
       (>= (s-nextBlock x) 0) (<= (s-nextBlock x) 3)
       (>= (s-nextToolOrdinal x) 0) (<= (s-nextToolOrdinal x) 3)
       (>= (s-events x) 0) (>= (s-parts x) 0) (>= (s-toolCalls x) 0)
       (>= (s-stateEntries x) 0) (>= (s-semantic x) 0) (>= (s-terminals x) 0)
       (>= (s-ord0 x) 0) (>= (s-ord1 x) 0) (>= (s-ord2 x) 0)
       (>= (s-arg0 x) 0) (>= (s-arg1 x) 0) (>= (s-arg2 x) 0)
       ;; exactly one open block, matching active
       (=> (s-open0 x) (= (s-active x) 0))
       (=> (s-open1 x) (= (s-active x) 1))
       (=> (s-open2 x) (= (s-active x) 2))
       ;; a block cannot be closed while open
       (not (and (openAt x 0) (closedAt x 0)))
       (not (and (openAt x 1) (closedAt x 1)))
       (not (and (openAt x 2) (closedAt x 2)))
       ;; nextBlock is monotonic and strictly above every known block index
       (=> (s-opened0 x) (> (s-nextBlock x) 0))
       (=> (s-opened1 x) (> (s-nextBlock x) 1))
       (=> (s-opened2 x) (> (s-nextBlock x) 2))
       (=> (s-closed0 x) (> (s-nextBlock x) 0))
       (=> (s-closed1 x) (> (s-nextBlock x) 1))
       (=> (s-closed2 x) (> (s-nextBlock x) 2))
       ;; a tool block must have been opened first
       (=> (s-tool0 x) (s-opened0 x))
       (=> (s-tool1 x) (s-opened1 x))
       (=> (s-tool2 x) (s-opened2 x))
       ;; ordinals/args exist only for tool blocks
       (=> (not (s-tool0 x)) (= (s-ord0 x) 0))
       (=> (not (s-tool1 x)) (= (s-ord1 x) 0))
       (=> (not (s-tool2 x)) (= (s-ord2 x) 0))))
(define-fun Inv ((x State)) Bool
  (and (Domain x)
       (S1 x) (S2 x) (S3 x) (S4 x) (S5 x) (Budget x)
       (<= (openCount x) 1)
       (=> (= (s-terminal x) 1) (= (openCount x) 0))
       (>= (s-events x) 0) (>= (s-semantic x) 0)))

(define-fun InitState () State
  (mkState false false false false false false false false false false
           false false false -1 0 0 false false 0 0 0 0 0 0 0 0 0 0 0 0 0 0))

(echo "Q_INIT: expect unsat")
(push)
(assert (and (>= input 0) (<= input 11)))
(assert (= s InitState))
(assert (not (Inv s)))
(check-sat)
(pop)

;; ---- Updates: one per rule -----------------------------------------------
;; Use helper constructors that copy unchanged fields explicitly.

(define-fun openAtBlock ((x State) (b Int) (tool Bool) (ord Int)) State
  (mkState
    (s-started x)
    (or (s-open0 x) (= b 0)) (or (s-open1 x) (= b 1)) (or (s-open2 x) (= b 2))
    (or (s-opened0 x) (= b 0)) (or (s-opened1 x) (= b 1)) (or (s-opened2 x) (= b 2))
    (s-closed0 x) (s-closed1 x) (s-closed2 x)
    (or (s-tool0 x) (and tool (= b 0))) (or (s-tool1 x) (and tool (= b 1)))
    (or (s-tool2 x) (and tool (= b 2)))
    b kindOf (s-terminal x) (s-deferredFinish x) (s-deferredUsage x)
    (ite (and tool (= b 0)) ord (s-ord0 x))
    (ite (and tool (= b 1)) ord (s-ord1 x))
    (ite (and tool (= b 2)) ord (s-ord2 x))
    (ite (= b 0) 0 (s-arg0 x)) (ite (= b 1) 0 (s-arg1 x))
    (ite (= b 2) 0 (s-arg2 x))
    (+ (s-nextBlock x) 1)
    (ite tool (+ (s-nextToolOrdinal x) 1) (s-nextToolOrdinal x))
    (+ (s-events x) 1) (+ (s-parts x) 1)
    (+ (s-toolCalls x) (ite tool 1 0))
    (+ (s-stateEntries x) (+ 2 (ite tool 1 0)))
    (s-semantic x) (s-terminals x)))

(define-fun closeActive ((x State)) State
  (mkState
    (s-started x)
    (and (s-open0 x) (not (= (s-active x) 0)))
    (and (s-open1 x) (not (= (s-active x) 1)))
    (and (s-open2 x) (not (= (s-active x) 2)))
    (s-opened0 x) (s-opened1 x) (s-opened2 x)
    (or (s-closed0 x) (= (s-active x) 0))
    (or (s-closed1 x) (= (s-active x) 1))
    (or (s-closed2 x) (= (s-active x) 2))
    (s-tool0 x) (s-tool1 x) (s-tool2 x)
    -1 0 (s-terminal x) (s-deferredFinish x) (s-deferredUsage x)
    (s-ord0 x) (s-ord1 x) (s-ord2 x)
    (s-arg0 x) (s-arg1 x) (s-arg2 x)
    (s-nextBlock x) (s-nextToolOrdinal x)
    (+ (s-events x) 1) (s-parts x) (s-toolCalls x) (s-stateEntries x)
    (s-semantic x) (s-terminals x)))
(define-fun closeActiveNoCharge ((x State)) State
  (mkState
    (s-started x)
    (and (s-open0 x) (not (= (s-active x) 0)))
    (and (s-open1 x) (not (= (s-active x) 1)))
    (and (s-open2 x) (not (= (s-active x) 2)))
    (s-opened0 x) (s-opened1 x) (s-opened2 x)
    (or (s-closed0 x) (= (s-active x) 0))
    (or (s-closed1 x) (= (s-active x) 1))
    (or (s-closed2 x) (= (s-active x) 2))
    (s-tool0 x) (s-tool1 x) (s-tool2 x)
    -1 0 (s-terminal x) (s-deferredFinish x) (s-deferredUsage x)
    (s-ord0 x) (s-ord1 x) (s-ord2 x)
    (s-arg0 x) (s-arg1 x) (s-arg2 x)
    (s-nextBlock x) (s-nextToolOrdinal x)
    (s-events x) (s-parts x) (s-toolCalls x) (s-stateEntries x)
    (s-semantic x) (s-terminals x)))

(define-fun nextOpenBlock ((x State)) State
  (openAtBlock x (s-nextBlock x) (= input 3) (s-nextToolOrdinal x)))

(define-fun stepUpdate ((x State)) State
  (ite (gStart x)
    (mkState true (s-open0 x) (s-open1 x) (s-open2 x)
      (s-opened0 x) (s-opened1 x) (s-opened2 x)
      (s-closed0 x) (s-closed1 x) (s-closed2 x)
      (s-tool0 x) (s-tool1 x) (s-tool2 x)
      (s-active x) (s-kind x) (s-terminal x)
      (s-deferredFinish x) (s-deferredUsage x)
      (s-ord0 x) (s-ord1 x) (s-ord2 x) (s-arg0 x) (s-arg1 x) (s-arg2 x)
      (s-nextBlock x) (s-nextToolOrdinal x)
      (+ (s-events x) 1) (s-parts x) (s-toolCalls x)
      (+ (s-stateEntries x) 1) (s-semantic x) (s-terminals x))
  (ite (gOpenBlock x) (nextOpenBlock x)
  (ite (gSwitchBlock x) (nextOpenBlock (closeActiveNoCharge x))
  (ite (gDeltaSameBlock x)
    (mkState (s-started x) (s-open0 x) (s-open1 x) (s-open2 x)
      (s-opened0 x) (s-opened1 x) (s-opened2 x)
      (s-closed0 x) (s-closed1 x) (s-closed2 x)
      (s-tool0 x) (s-tool1 x) (s-tool2 x)
      (s-active x) (s-kind x) (s-terminal x)
      (s-deferredFinish x) (s-deferredUsage x)
      (s-ord0 x) (s-ord1 x) (s-ord2 x)
      (ite (and (= input 4) (= (s-active x) 0)) (+ (s-arg0 x) 1) (s-arg0 x))
      (ite (and (= input 4) (= (s-active x) 1)) (+ (s-arg1 x) 1) (s-arg1 x))
      (ite (and (= input 4) (= (s-active x) 2)) (+ (s-arg2 x) 1) (s-arg2 x))
      (s-nextBlock x) (s-nextToolOrdinal x)
      (+ (s-events x) 1) (s-parts x) (s-toolCalls x) (s-stateEntries x)
      (+ (s-semantic x) 1) (s-terminals x))
  (ite (gBlockEnd x) (closeActive x)
  (ite (gDeferFinish x)
    (mkState (s-started x) (s-open0 x) (s-open1 x) (s-open2 x)
      (s-opened0 x) (s-opened1 x) (s-opened2 x)
      (s-closed0 x) (s-closed1 x) (s-closed2 x)
      (s-tool0 x) (s-tool1 x) (s-tool2 x)
      (s-active x) (s-kind x) (s-terminal x)
      true (s-deferredUsage x)
      (s-ord0 x) (s-ord1 x) (s-ord2 x) (s-arg0 x) (s-arg1 x) (s-arg2 x)
      (s-nextBlock x) (s-nextToolOrdinal x)
      (+ (s-events x) 1) (s-parts x) (s-toolCalls x) (s-stateEntries x)
      (s-semantic x) (s-terminals x))
  (ite (gDeferUsage x)
    (mkState (s-started x) (s-open0 x) (s-open1 x) (s-open2 x)
      (s-opened0 x) (s-opened1 x) (s-opened2 x)
      (s-closed0 x) (s-closed1 x) (s-closed2 x)
      (s-tool0 x) (s-tool1 x) (s-tool2 x)
      (s-active x) (s-kind x) (s-terminal x)
      (s-deferredFinish x) true
      (s-ord0 x) (s-ord1 x) (s-ord2 x) (s-arg0 x) (s-arg1 x) (s-arg2 x)
      (s-nextBlock x) (s-nextToolOrdinal x)
      (+ (s-events x) 1) (s-parts x) (s-toolCalls x) (s-stateEntries x)
      (s-semantic x) (s-terminals x))
  (ite (or (gEofRelease x) (gExplicitSuccess x))
    (mkState (s-started x) (s-open0 x) (s-open1 x) (s-open2 x)
      (s-opened0 x) (s-opened1 x) (s-opened2 x)
      (s-closed0 x) (s-closed1 x) (s-closed2 x)
      (s-tool0 x) (s-tool1 x) (s-tool2 x)
      (s-active x) (s-kind x) 1
      (s-deferredFinish x) (s-deferredUsage x)
      (s-ord0 x) (s-ord1 x) (s-ord2 x) (s-arg0 x) (s-arg1 x) (s-arg2 x)
      (s-nextBlock x) (s-nextToolOrdinal x)
      (+ (s-events x) 1) (s-parts x) (s-toolCalls x) (s-stateEntries x)
      (s-semantic x) (+ (s-terminals x) 1))
  (ite (gErrorTerminal x)
  ;; gErrorTerminal, including the conditional event charge.
  (mkState (s-started x) (s-open0 x) (s-open1 x) (s-open2 x)
      (s-opened0 x) (s-opened1 x) (s-opened2 x)
      (s-closed0 x) (s-closed1 x) (s-closed2 x)
      (s-tool0 x) (s-tool1 x) (s-tool2 x)
      (s-active x) (s-kind x) 2
      (s-deferredFinish x) (s-deferredUsage x)
      (s-ord0 x) (s-ord1 x) (s-ord2 x) (s-arg0 x) (s-arg1 x) (s-arg2 x)
      (s-nextBlock x) (s-nextToolOrdinal x)
      (+ (s-events x) (ite (canCharge x 1 0 0 0 0) 1 0))
      (s-parts x) (s-toolCalls x) (s-stateEntries x)
      (s-semantic x) (+ (s-terminals x) 1))
  ;; fallback reject: no state change.
  x))))))))))

;; ---- Q_STEP: one-step induction for every rule ---------------------------
(echo "Q_STEP: expect unsat")
(push)
(assert (and (>= input 0) (<= input 11)))
(assert (Inv s))
(assert (not (Inv (stepUpdate s))))
(check-sat)
(pop)

;; ---- Q_ARGS: argument registers count tool deltas and nothing else ---------
(echo "Q_ARGS: expect unsat")
(push)
(declare-const b Int)
(assert (and (>= input 0) (<= input 11)))
(assert (and (>= b 0) (<= b 2)))
(assert (Inv s))
(assert (gDeltaSameBlock s))
(assert (not (= (argAt (stepUpdate s) b)
                (+ (argAt s b) (ite (and (= input 4) (= b (s-active s))) 1 0)))))
(check-sat)
(pop)

;; ---- First two emitted outputs, in order, for every rule ------------------
;; Labels: 0 none, 1 start, 2 block_start, 3 tool_start, 4 delta,
;; 5 tool_delta_empty, 6 block_end, 7 deferred, 8 success, 9 error, 10 reject.
(define-fun closesEmptyTool ((x State)) Bool
  (and (= (s-kind x) 3) (= (argAt x (s-active x)) 0)))
(define-fun openLabel () Int (ite (= input 3) 3 2))
(define-fun out1 ((x State)) Int
  (ite (gStart x) 1
  (ite (gOpenBlock x) openLabel
  (ite (gSwitchBlock x) (ite (closesEmptyTool x) 5 6)
  (ite (gDeltaSameBlock x) 4
  (ite (gBlockEnd x) (ite (closesEmptyTool x) 5 6)
  (ite (or (gDeferFinish x) (gDeferUsage x)) 7
  (ite (or (gEofRelease x) (gExplicitSuccess x)) 8
  (ite (gErrorTerminal x) 9 10)))))))))
(define-fun out2 ((x State)) Int
  (ite (gSwitchBlock x) (ite (closesEmptyTool x) 6 openLabel)
  (ite (and (gBlockEnd x) (closesEmptyTool x)) 6 0)))

;; ---- Q_SYNTHESIS: closing a zero-argument tool emits "{}" first -----------
;; For any transition after which an open tool block with no argument bytes is
;; no longer open, the emitted sequence starts tool_delta_empty, block_end.
(echo "Q_SYNTHESIS: expect unsat")
(push)
(declare-const b Int)
(assert (and (>= input 0) (<= input 11)))
(assert (and (>= b 0) (<= b 2)))
(assert (Inv s))
(assert (and (openAt s b) (toolAt s b) (= (argAt s b) 0)))
(assert (not (openAt (stepUpdate s) b)))
(assert (not (and (= (out1 s) 5) (= (out2 s) 6))))
(check-sat)
(pop)

(exit)
