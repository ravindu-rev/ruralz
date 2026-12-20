// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The header list encoding.

use alloc::string::String;
use alloc::vec::Vec;

use crate::abi::Err;

/// One request header field: a lowercased name and one value.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Header {
    /// The field name, lowercased.
    pub name: String,
    /// One value, as received.
    pub value: Vec<u8>,
}

/// Reads the header list encoding: repeated little-endian u32 name length,
/// name, u32 value length, value. A malformed list is `Invalid`.
pub(crate) fn decode(mut b: &[u8]) -> Result<Vec<Header>, Err> {
    let mut out = Vec::new();
    while !b.is_empty() {
        let (name, rest) = field(b).ok_or(Err::Invalid)?;
        let (value, rest) = field(rest).ok_or(Err::Invalid)?;
        let name = core::str::from_utf8(name).map_err(|_| Err::Invalid)?;
        out.push(Header {
            name: String::from(name),
            value: value.to_vec(),
        });
        b = rest;
    }
    Ok(out)
}

/// Splits a little-endian u32 length and that many bytes off `b`.
fn field(b: &[u8]) -> Option<(&[u8], &[u8])> {
    let n = u32::from_le_bytes(b.get(..4)?.try_into().ok()?) as usize;
    let rest = &b[4..];
    if n > rest.len() {
        return None;
    }
    Some(rest.split_at(n))
}

#[cfg(test)]
mod tests {
    use super::*;
    use alloc::vec;

    fn encode(fields: &[(&str, &str)]) -> Vec<u8> {
        let mut b = Vec::new();
        for (n, v) in fields {
            b.extend_from_slice(&(n.len() as u32).to_le_bytes());
            b.extend_from_slice(n.as_bytes());
            b.extend_from_slice(&(v.len() as u32).to_le_bytes());
            b.extend_from_slice(v.as_bytes());
        }
        b
    }

    #[test]
    fn decodes_and_refuses_truncation() {
        let b = encode(&[("accept", "*/*"), ("x-a", "")]);
        let hs = decode(&b).unwrap();
        assert_eq!(
            hs,
            vec![
                Header {
                    name: "accept".into(),
                    value: b"*/*".to_vec()
                },
                Header {
                    name: "x-a".into(),
                    value: Vec::new()
                },
            ]
        );
        for cut in [2, 7, b.len() - 1] {
            assert_eq!(decode(&b[..cut]), Err(Err::Invalid));
        }
    }
}
