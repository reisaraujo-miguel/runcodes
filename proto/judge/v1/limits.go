package judgev1

/*
MaxMessageBytes bounds one gRPC message on both peers. A CaseResultEvent
carries the submission's own output, which can be large, so the backend and the
judge raise gRPC's 4 MiB default instead of failing a run on a big frame.

The value lives with the wire contract so the two services cannot drift: a
sender with a larger limit than the receiver would make the stream fail with
ResourceExhausted and replay the same event on every reconnect.
*/
const MaxMessageBytes = 16 << 20
