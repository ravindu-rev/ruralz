// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//! The output buffer protocol and guest addresses.

use alloc::vec;
use alloc::vec::Vec;

use crate::error::{Error, check};

/// The first capacity an output buffer gets.
pub(crate) const INITIAL_OUTPUT: usize = 256;

/// Returns the guest address of `b`'s first byte, 0 for an empty `b`.
pub(crate) fn addr(b: &[u8]) -> u32 {
    if b.is_empty() {
        0
    } else {
        b.as_ptr() as usize as u32
    }
}

/// Returns the guest address of `b`'s first byte, 0 for an empty `b`.
pub(crate) fn addr_mut(b: &mut [u8]) -> u32 {
    if b.is_empty() {
        0
    } else {
        b.as_mut_ptr() as usize as u32
    }
}

/// Returns `n` as the ABI's u32 length.
pub(crate) fn len(b: &[u8]) -> u32 {
    b.len() as u32
}

/// Zeroes `b`, which held host data, so it leaves no copy when freed.
pub(crate) fn zero(b: &mut [u8]) {
    for x in b.iter_mut() {
        // A volatile write, so the compiler keeps the zeroing of a buffer
        // it is about to free.
        unsafe { core::ptr::write_volatile(x, 0) };
    }
}

/// Runs one output-buffer call, `call(buf)`, until its value fits: the
/// host returns the full length, writing nothing when it passes the
/// capacity, so a larger buffer is allocated and the call retried. The
/// buffers the host wrote into are zeroed before they are freed; the
/// result is a fresh copy.
pub(crate) fn read_output(mut call: impl FnMut(&mut [u8]) -> i32) -> Result<Vec<u8>, Error> {
    let mut buf = vec![0u8; INITIAL_OUTPUT];
    loop {
        let n = match check(call(&mut buf)) {
            Ok(n) => n as usize,
            Err(e) => {
                zero(&mut buf);
                return Err(e);
            }
        };
        if n <= buf.len() {
            let out = buf[..n].to_vec();
            zero(&mut buf);
            return Ok(out);
        }
        zero(&mut buf);
        buf = vec![0u8; n];
    }
}

/// Reads a body or chunk through `read(buf)`, which returns the bytes it
/// wrote, 0 at the end, until the end.
pub(crate) fn read_stream(mut read: impl FnMut(&mut [u8]) -> i32) -> Result<Vec<u8>, Error> {
    let mut buf = vec![0u8; 4096];
    let mut out = Vec::new();
    let result = loop {
        match check(read(&mut buf)) {
            Ok(0) => break Ok(()),
            Ok(n) => out.extend_from_slice(&buf[..n as usize]),
            Err(e) => break Err(e),
        }
    };
    zero(&mut buf);
    match result {
        Ok(()) => Ok(out),
        Err(e) => {
            zero(&mut out);
            Err(e)
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::abi::Err;
    use alloc::vec::Vec;

    #[test]
    fn output_fits_or_retries() {
        let value = vec![b'v'; INITIAL_OUTPUT + 10];
        let mut seen: Vec<usize> = Vec::new();
        let got = read_output(|buf| {
            seen.push(buf.len());
            if buf.len() < value.len() {
                buf[..7].copy_from_slice(b"partial");
            } else {
                buf[..value.len()].copy_from_slice(&value);
            }
            value.len() as i32
        });
        assert_eq!(got.unwrap(), value);
        assert_eq!(seen, vec![INITIAL_OUTPUT, INITIAL_OUTPUT + 10]);
        assert_eq!(read_output(|_| -1), Err(Err::Absent));
        assert_eq!(read_output(|_| -99), Err(Err::Unspecified));
    }

    #[test]
    fn stream_reads_to_the_end() {
        let src = vec![b'a'; 9000];
        let mut off = 0;
        let got = read_stream(|buf| {
            let n = buf.len().min(src.len() - off);
            buf[..n].copy_from_slice(&src[off..off + n]);
            off += n;
            n as i32
        });
        assert_eq!(got.unwrap(), src);
        assert_eq!(read_stream(|_| -2), Err(Err::Phase));
    }

    #[test]
    fn zeroes() {
        let mut b = vec![1u8, 2, 3];
        zero(&mut b);
        assert_eq!(b, vec![0, 0, 0]);
    }
}
