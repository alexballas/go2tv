//go:build !(android || ios)

package airplay

// ptpSupported: desktops can serve PTP when they may bind UDP 319 and 320.
const ptpSupported = true
