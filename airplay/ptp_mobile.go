//go:build android || ios

package airplay

// ptpSupported: mobile apps cannot bind UDP 319 and 320.
const ptpSupported = false
