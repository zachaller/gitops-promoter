//! Pure helpers: SafeName / SafeLabel (C-50, C-51) and Go-style durations (C-60, C-61).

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

fn fnv1a32(bytes: &[u8]) -> u32 {
    let mut h: u32 = 2166136261;
    for b in bytes {
        h ^= *b as u32;
        h = h.wrapping_mul(16777619);
    }
    h
}

/// C-50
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
    format!("{stem}-{hash}")
}

/// C-51
pub fn safe_label(s: &str) -> String {
    let v = collapse_non_alnum(s);
    let v = if v.len() > 63 { v[v.len() - 63..].to_string() } else { v };
    v.trim_matches('-').to_string()
}

const NS: i128 = 1;
const US: i128 = 1_000;
const MS: i128 = 1_000_000;
const SEC: i128 = 1_000_000_000;
const MIN: i128 = 60 * SEC;
const HOUR: i128 = 60 * MIN;

/// Parse a Go-style duration string into nanoseconds (C-60).
pub fn parse_duration(input: &str) -> Result<i128, String> {
    let err = || format!("invalid duration {:?}", input);
    let mut s = input;
    let mut neg = false;
    if let Some(r) = s.strip_prefix('-') {
        neg = true;
        s = r;
    } else if let Some(r) = s.strip_prefix('+') {
        s = r;
    }
    if s == "0" {
        return Ok(0);
    }
    if s.is_empty() {
        return Err(err());
    }
    let mut total: i128 = 0;
    while !s.is_empty() {
        // integer part
        let int_end = s.find(|c: char| !c.is_ascii_digit()).unwrap_or(s.len());
        let int_part = &s[..int_end];
        s = &s[int_end..];
        let mut frac_part = "";
        if let Some(r) = s.strip_prefix('.') {
            let fe = r.find(|c: char| !c.is_ascii_digit()).unwrap_or(r.len());
            frac_part = &r[..fe];
            s = &r[fe..];
        }
        if int_part.is_empty() && frac_part.is_empty() {
            return Err(err());
        }
        let unit_end = s
            .find(|c: char| c == '.' || c.is_ascii_digit())
            .unwrap_or(s.len());
        let unit_str = &s[..unit_end];
        s = &s[unit_end..];
        let unit = match unit_str {
            "ns" => NS,
            "us" | "µs" | "μs" => US,
            "ms" => MS,
            "s" => SEC,
            "m" => MIN,
            "h" => HOUR,
            _ => return Err(err()),
        };
        let iv: i128 = if int_part.is_empty() {
            0
        } else {
            if int_part.len() > 30 {
                return Err(err());
            }
            int_part.parse().map_err(|_| err())?
        };
        let mut v = iv.checked_mul(unit).ok_or_else(err)?;
        if !frac_part.is_empty() {
            // take up to 30 digits of fraction
            let fp = if frac_part.len() > 30 { &frac_part[..30] } else { frac_part };
            let fv: i128 = fp.parse().map_err(|_| err())?;
            let scale = 10i128.pow(fp.len() as u32);
            v += fv * unit / scale;
        }
        total = total.checked_add(v).ok_or_else(err)?;
        if total > i64::MAX as i128 + 1 {
            return Err(err());
        }
    }
    if neg {
        total = -total;
    }
    if total > i64::MAX as i128 || total < i64::MIN as i128 {
        return Err(err());
    }
    Ok(total)
}

/// Format nanoseconds in Go's canonical time.Duration form (C-61).
pub fn format_duration(d: i128) -> String {
    if d == 0 {
        return "0s".to_string();
    }
    let neg = d < 0;
    let u = d.unsigned_abs();
    let mut out = String::new();
    if u < SEC as u128 {
        let (unit, name) = if u < US as u128 {
            (1u128, "ns")
        } else if u < MS as u128 {
            (US as u128, "µs")
        } else {
            (MS as u128, "ms")
        };
        out.push_str(&frac(u / unit, u % unit, unit));
        out.push_str(name);
    } else {
        let total_secs = u / SEC as u128;
        let nanos = u % SEC as u128;
        let h = total_secs / 3600;
        let m = (total_secs / 60) % 60;
        let s = total_secs % 60;
        if h > 0 {
            out.push_str(&format!("{h}h"));
        }
        if h > 0 || m > 0 {
            out.push_str(&format!("{m}m"));
        }
        out.push_str(&frac(s, nanos, SEC as u128));
        out.push('s');
    }
    if neg {
        format!("-{out}")
    } else {
        out
    }
}

fn frac(whole: u128, rem: u128, unit: u128) -> String {
    if rem == 0 {
        return whole.to_string();
    }
    let digits = (unit as f64).log10().round() as usize;
    let mut f = format!("{:0width$}", rem, width = digits);
    while f.ends_with('0') {
        f.pop();
    }
    format!("{whole}.{f}")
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
    }

    #[test]
    fn labels() {
        assert_eq!(safe_label("environment/development"), "environment-development");
        assert_eq!(safe_label("--Hello World!!"), "Hello-World");
        let s = format!("prefix/{}/env", "abcdefghij".repeat(7));
        assert_eq!(
            safe_label(&s),
            format!("bcdefghij{}-env", "abcdefghij".repeat(5))
        );
        assert_eq!(safe_label(""), "");
    }

    #[test]
    fn durations() {
        for (i, o) in [
            ("1h", "1h0m0s"),
            ("24h", "24h0m0s"),
            ("90m", "1h30m0s"),
            ("125s", "2m5s"),
            ("10s", "10s"),
            ("1.5s", "1.5s"),
            ("59m59.25s", "59m59.25s"),
            ("0", "0s"),
            ("0s", "0s"),
            ("1.5ms", "1.5ms"),
            ("250us", "250µs"),
            ("250µs", "250µs"),
            ("1.5h", "1h30m0s"),
            ("500ms", "500ms"),
            ("2h45m30.5s", "2h45m30.5s"),
            ("-1m", "-1m0s"),
            ("7ns", "7ns"),
            (".5s", "500ms"),
            ("1h0.5m", "1h0m30s"),
        ] {
            assert_eq!(format_duration(parse_duration(i).unwrap()), o, "input {i}");
        }
        for bad in ["", "1", "x", "1x", "-", ".s", "1.2.3s"] {
            assert!(parse_duration(bad).is_err(), "bad {bad}");
        }
    }
}
