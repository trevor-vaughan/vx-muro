// Bumping FIPS_MODULE (Taskfile.yml) to a new minor needs its fips140v<major.minor> tag here; the `FIPS module pin` spec in main_test.go checks.
//go:build fips140v1.0 || fips140v1.26

//go:debug fips140=on

package main
