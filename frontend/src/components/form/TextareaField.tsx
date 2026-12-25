import { useCallback } from "react";
import type { WidgetProps } from "@rjsf/utils";
import styles from "./form.module.css";

export default function TextareaField(props: WidgetProps) {
  const { id, value, onChange, onBlur, placeholder, readonly, required, options } = props;
  const handleChange = useCallback(
    (e: React.ChangeEvent<HTMLTextAreaElement>) => onChange(e.target.value === "" ? undefined : e.target.value),
    [onChange],
  );
  const handleBlur = useCallback(
    (e: React.FocusEvent<HTMLTextAreaElement>) => onBlur && onBlur(id, e.target.value),
    [id, onBlur],
  );
  return (
    <textarea
      id={id}
      className={`${styles.input} ${styles.textarea}`}
      value={value ?? ""}
      onChange={handleChange}
      onBlur={handleBlur}
      placeholder={placeholder}
      readOnly={readonly}
      required={required}
      rows={typeof options.rows === "number" ? options.rows : 4}
    />
  );
}
