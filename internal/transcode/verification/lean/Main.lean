import TranscodeModel.Lifecycle
import TranscodeModel.Render

open TranscodeModel

def parseInput (s : String) : Option Input :=
  match s with
  | "start" => some .start
  | "text" => some .text
  | "reasoning" => some .reasoning
  | "tool_start" => some .toolStart
  | "tool_delta" => some .toolDelta
  | "block_end" => some .blockEnd
  | "finish" => some .finish
  | "usage" => some .usage
  | "success" => some .success
  | "error" => some .error
  | "eof" => some .eof
  | "after_terminal" => some .afterTerminal
  | _ => none

def terminalStr : Terminal → String
  | .none => "none"
  | .success => "success"
  | .error => "error"

def main : IO Unit := do
  let stdin ← IO.getStdin
  let content ← stdin.readToEnd
  for line in content.splitOn "\n" do
    let trimmed := line.trimAscii.toString
    if trimmed.isEmpty then
      continue
    let tokens := trimmed.splitOn " "
    let parsed := tokens.filterMap parseInput
    let final := run {} parsed
    IO.println s!"terminal={terminalStr final.terminal} events={final.events}"
