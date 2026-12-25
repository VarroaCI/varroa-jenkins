import { useCallback } from "react";
import type { WidgetProps } from "@rjsf/utils";
import styles from "./form.module.css";

/** A masked text field. The value lives in the state of the form alone. */
export default function PasswordField(props: WidgetProps) {
  const { id, value, onChange, onBlur, placeholder, readonly, required } = props;
  const handleChange = useCallback(
    (e: React.ChangeEvent<HTMLInputElement>) => onChange(e.target.value === "" ? undefined : e.target.value),
    [onChange],
  );
  const handleBlur = useCallback(
    (e: React.FocusEvent<HTMLInputElement>) => onBlur && onBlur(id, e.target.value),
    [id, onBlur],
  );
  return (
    <input
      id={id}
      className={styles.input}
      type="password"
      value={value ?? ""}
      onChange={handleChange}
      onBlur={handleBlur}
      placeholder={placeholder}
      readOnly={readonly}
      required={required}
      // A browser fills no stored login into a field with this value.
      autoComplete="new-password"
    />
  );
}
