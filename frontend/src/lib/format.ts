/**
 * Formats x rounded to `digits` significant figures as a plain decimal
 * string: no exponent notation and no trailing zeros (2.681, 0.05263, 73.4,
 * 1250). Returns '' for non-finite input. Used for derived display values
 * (e.g. the Scale shown next to an entered Size) that the user may copy or
 * pin verbatim, so the string must round-trip through parseFloat.
 */
export function formatSignificant(x: number, digits = 4): string {
  if (!Number.isFinite(x)) return '';
  if (x === 0) return '0';
  // Round first, then read the decimal exponent from the rounded value's
  // exponential form — exact, unlike floor(log10(x)), and correct when
  // rounding carries into the next power of ten (9.9996 → 10.00).
  const rounded = Number(x.toPrecision(digits));
  const exp = parseInt(rounded.toExponential().split('e')[1], 10);
  const decimals = Math.min(100, Math.max(0, digits - 1 - exp));
  let s = rounded.toFixed(decimals);
  if (s.includes('.')) s = s.replace(/0+$/, '').replace(/\.$/, '');
  return s;
}
