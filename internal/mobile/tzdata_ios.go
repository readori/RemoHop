package mobile

// iOS has no zone database Go can read from an app: the copy in the Go
// library (about 450 kB) lets SetTimeZone load the device's zone with its
// daylight saving rules. Android has its own (Go reads it).
import _ "time/tzdata"
