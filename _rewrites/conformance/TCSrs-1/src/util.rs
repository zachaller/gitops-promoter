//! Helpers: Go-compatible durations (rule C-60/C-61), SafeName (C-50) and SafeLabel (C-51).

/// Parses a duration string in Go's `time.ParseDuration` format. Returns nanoseconds.
pub fn parse_duration(s: &str) -> Result<i64, String> {
    let orig = s;
    let err = || format!("time: invalid duration \"{}\"", orig);
    let mut s = s;
    let mut neg = false;
    if let Some(c) = s.chars().next() {
        if c == '-' || c == '+' {
            neg = c == '-';
            s = &s[1..];
        }
    }
    if s == "0" {
        return Ok(0);
    }
    if s.is_empty() {
        return Err(err());
    }
    let mut total: u128 = 0;
    let bytes = s.as_bytes();
    let mut i = 0usize;
    while i < bytes.len() {
        // The next character must be [0-9.]
        if !(bytes[i] == b'.' || bytes[i].is_ascii_digit()) {
            return Err(err());
        }
        // integer part
        let start = i;
        let mut v: u128 = 0;
        while i < bytes.len() && bytes[i].is_ascii_digit() {
            v = v * 10 + (bytes[i] - b'0') as u128;
            if v > (1u128 << 63) {
                return Err(err());
            }
            i += 1;
        }
        let pre = i != start;
        // fraction
        let mut f: u128 = 0;
        let mut scale: f64 = 1.0;
        let mut post = false;
        if i < bytes.len() && bytes[i] == b'.' {
            i += 1;
            let fs = i;
            let mut overflow = false;
            while i < bytes.len() && bytes[i].is_ascii_digit() {
                if !overflow {
                    if f > (u64::MAX as u128) / 10 {
                        overflow = true;
                    } else {
                        f = f * 10 + (bytes[i] - b'0') as u128;
                        scale *= 10.0;
                    }
                }
                i += 1;
            }
            post = i != fs;
        }
        if !pre && !post {
            return Err(err());
        }
        // unit
        let us = i;
        while i < bytes.len() && bytes[i] != b'.' && !bytes[i].is_ascii_digit() {
            i += 1;
        }
        if us == i {
            return Err(format!("time: missing unit in duration \"{}\"", orig));
        }
        let unit_str = &s[us..i];
        let unit: u128 = match unit_str {
            "ns" => 1,
            "us" | "\u{00b5}s" | "\u{03bc}s" => 1_000,
            "ms" => 1_000_000,
            "s" => 1_000_000_000,
            "m" => 60_000_000_000,
            "h" => 3_600_000_000_000,
            _ => return Err(format!("time: unknown unit \"{}\" in duration \"{}\"", unit_str, orig)),
        };
        if v > (1u128 << 63) / unit {
            return Err(err());
        }
        v *= unit;
        if f > 0 {
            v += (f as f64 * (unit as f64 / scale)) as u128;
            if v > (1u128 << 63) {
                return Err(err());
            }
        }
        total += v;
        if total > (1u128 << 63) {
            return Err(err());
        }
    }
    if neg {
        Ok((-(total as i128)) as i64)
    } else {
        if total > (i64::MAX as u128) {
            return Err(err());
        }
        Ok(total as i64)
    }
}

fn fmt_frac(v: u64, prec: u32) -> (String, u64) {
    // Returns the fractional part (".ddd" with trailing zeros removed, or "") and v / 10^prec.
    let mut v = v;
    let mut digits: Vec<u8> = Vec::new();
    let mut print = false;
    for _ in 0..prec {
        let digit = (v % 10) as u8;
        print = print || digit != 0;
        if print {
            digits.push(b'0' + digit);
        }
        v /= 10;
    }
    let mut s = String::new();
    if print {
        s.push('.');
        for d in digits.iter().rev() {
            s.push(*d as char);
        }
    }
    (s, v)
}

/// Formats nanoseconds like Go's `time.Duration.String()` (rule C-61).
pub fn format_duration(d: i64) -> String {
    let neg = d < 0;
    let u: u64 = if neg { (d as i128).unsigned_abs() as u64 } else { d as u64 };
    let mut out;
    if u < 1_000_000_000 {
        if u == 0 {
            return "0s".to_string();
        }
        let (prec, unit) = if u < 1_000 {
            (0, "ns")
        } else if u < 1_000_000 {
            (3, "\u{00b5}s")
        } else {
            (6, "ms")
        };
        let (frac, int) = fmt_frac(u, prec);
        out = format!("{}{}{}", int, frac, unit);
    } else {
        let (frac, mut rest) = fmt_frac(u, 9);
        let secs = rest % 60;
        rest /= 60;
        out = format!("{}{}s", secs, frac);
        if rest > 0 {
            let mins = rest % 60;
            rest /= 60;
            out = format!("{}m{}", mins, out);
            if rest > 0 {
                out = format!("{}h{}", rest, out);
            }
        }
    }
    if neg {
        out.insert(0, '-');
    }
    out
}

fn collapse_non_alnum(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    let mut in_run = false;
    for c in s.chars() {
        if c.is_ascii_alphanumeric() {
            out.push(c);
            in_run = false;
        } else if !in_run {
            out.push('-');
            in_run = true;
        }
    }
    out
}

fn fnv1a32(data: &[u8]) -> u32 {
    let mut h: u32 = 2166136261;
    for b in data {
        h ^= *b as u32;
        h = h.wrapping_mul(16777619);
    }
    h
}

/// Rule C-50.
pub fn safe_name(s: &str) -> String {
    let stem = collapse_non_alnum(s).to_lowercase();
    let hash = format!("{:x}", fnv1a32(stem.as_bytes()));
    let budget = 253 - hash.len() - 1;
    let mut stem = stem.trim_matches('-').to_string();
    if stem.is_empty() {
        stem = "x".to_string();
    }
    if stem.len() > budget {
        stem.truncate(budget);
    }
    let mut stem = stem.trim_end_matches('-').to_string();
    if stem.is_empty() {
        stem = "x".to_string();
    }
    format!("{}-{}", stem, hash)
}

/// Rule C-51.
pub fn safe_label(s: &str) -> String {
    let mut v = collapse_non_alnum(s);
    if v.len() > 63 {
        v = v[v.len() - 63..].to_string();
    }
    v.trim_matches('-').to_string()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn names() {
        assert_eq!(safe_name("a"), "a-e40c292c");
        assert_eq!(
            safe_name("my-tcs-environment/development-timed"),
            "my-tcs-environment-development-timed-5e50204a"
        );
        assert_eq!(safe_name("--Hello World!!"), "hello-world-d01d498");
        let long = format!("{}/x", "abcdefghij".repeat(30));
        let n = safe_name(&long);
        assert_eq!(n.len(), 253);
        assert!(n.ends_with("-e355a22c"));
        assert_eq!(&n[..244], &"abcdefghij".repeat(30)[..244]);
        assert_eq!(safe_label("environment/development"), "environment-development");
        assert_eq!(safe_label("--Hello World!!"), "Hello-World");
        let l = format!("prefix/{}/env", "abcdefghij".repeat(7));
        assert_eq!(safe_label(&l), format!("bcdefghij{}-env", "abcdefghij".repeat(5)));
        assert_eq!(safe_label(""), "");
    }

    #[test]
    fn durations() {
        let cases = [
            ("10s", "10s"),
            ("1h30m", "1h30m0s"),
            ("1.5h", "1h30m0s"),
            ("500ms", "500ms"),
            ("2h45m30.5s", "2h45m30.5s"),
            ("0", "0s"),
            ("1h", "1h0m0s"),
            ("24h", "24h0m0s"),
            ("125s", "2m5s"),
            ("1.5s", "1.5s"),
            ("59m59.25s", "59m59.25s"),
            ("1.5ms", "1.5ms"),
            ("250us", "250\u{00b5}s"),
            ("250µs", "250\u{00b5}s"),
            ("-5m", "-5m0s"),
            ("1ns", "1ns"),
            ("+3s", "3s"),
            (".5s", "500ms"),
            ("1h0.5m", "1h0m30s"),
        ];
        for (i, o) in cases {
            assert_eq!(format_duration(parse_duration(i).unwrap()), o, "{}", i);
        }
        assert!(parse_duration("").is_err());
        assert!(parse_duration("5").is_err());
        assert!(parse_duration("5x").is_err());
        assert!(parse_duration("abc").is_err());
        assert!(parse_duration(".s").is_err());
        assert_eq!(format_duration(i64::MIN), "-2562047h47m16.854775808s");
        assert_eq!(parse_duration("-2562047h47m16.854775808s").unwrap(), i64::MIN);
        assert!(parse_duration("2562047h47m16.854775808s").is_err());
    }
}
