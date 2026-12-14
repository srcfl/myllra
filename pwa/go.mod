module github.com/srcfl/myllra/pwa

go 1.26.0

// npm packages may carry Go files of their own; they are none of ours.
ignore ./web/node_modules

require github.com/srcfl/myllra v0.0.0

replace github.com/srcfl/myllra => ../
