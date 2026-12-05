//! The harness's own guard: it must never let a test reach a database whose name does not end in
//! `_test`. No database needed.

mod common;

use common::check_test_url;

#[test]
fn a_test_database_url_passes() {
    assert!(check_test_url("postgres://myllra:myllra@127.0.0.1:5432/myllra_test").is_ok());
    assert!(check_test_url("postgres://h:h@db/myllra_ci_test?sslmode=disable").is_ok());
}

#[test]
fn a_name_without_the_test_suffix_is_refused() {
    for url in [
        "postgres://myllra:myllra@127.0.0.1:5432/myllra",
        "postgres://myllra:myllra@127.0.0.1:5432/myllra_testing",
        "postgres://myllra:myllra@127.0.0.1:5432/",
        "postgres://myllra:myllra@127.0.0.1:5432",
        "postgres://myllra:myllra@127.0.0.1:5432/_test",
        "postgres://myllra:myllra@127.0.0.1:5432/myllra/x_test",
    ] {
        assert!(check_test_url(url).is_err(), "{url} passed");
    }
}

#[test]
fn a_dbname_in_the_query_is_refused() {
    for url in [
        "postgres://myllra:myllra@127.0.0.1:5432/x_test?dbname=myllra",
        "postgres://myllra:myllra@127.0.0.1:5432/x_test?sslmode=disable&dbname=myllra",
        "postgres://myllra:myllra@127.0.0.1:5432/x_test?DBNAME=myllra",
        "postgres://myllra:myllra@127.0.0.1:5432/x_test?dbname=y_test",
    ] {
        assert!(check_test_url(url).is_err(), "{url} passed");
    }
}

#[test]
fn not_a_url_is_refused() {
    assert!(check_test_url("myllra_test").is_err());
}
