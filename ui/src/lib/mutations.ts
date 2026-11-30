// Successful writes advance this sequence. The workspace store uses it as a
// fence: a refresh that started before a write cannot be reused as the
// post-write snapshot, because its response may predate the committed change.
let sequence = 0

export function noteMutation(): void {
  sequence += 1
}

export function mutationSequence(): number {
  return sequence
}
