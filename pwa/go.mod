module github.com/srcfl/myllra/pwa

go 1.26.0

// npm packages may carry Go files of their own; they are none of ours.
ignore ./web/node_modules

require github.com/srcfl/myllra v0.0.0

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.13.0 // indirect
	github.com/jackc/puddle/v2 v2.2.4 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/text v0.41.0 // indirect
)

replace github.com/srcfl/myllra => ../
