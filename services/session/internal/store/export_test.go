package store

// These let the external test package (store_test) reuse the package's database setup, so
// an end-to-end test that needs the api package, which imports store, shares one migration
// run and one connection recipe with the tests here.
var (
	TestDB    = testDB
	NewPlayer = newPlayer
)
