import { itemRefKey } from "../context/ComposerContext";
import type { ComposedInput, ComposedItemRef } from "../types";

/** The inputs that the bundle editor does not show. Only an `itemRef` input is editable. */
export function preservedInputs(inputs: ComposedInput[] = []): ComposedInput[] {
  return inputs.filter((input) => !input.itemRef);
}

/**
 * Builds the input list of an edited bundle from the original list and the edited items.
 * The order is the merge order, so each preserved input keeps its place:
 * an input after the last original item stays after every item, and any other input
 * follows as many items as the number of items before it that the edit kept.
 */
export function mergeBundleInputs(original: ComposedInput[] = [], items: ComposedItemRef[]): ComposedInput[] {
  const kept = new Set(items.map(itemRefKey));
  const lastItem = original.reduce((last, input, index) => (input.itemRef ? index : last), -1);
  // beforeItem[i] holds the preserved inputs that go directly before items[i]. The last entry follows every item.
  const beforeItem: ComposedInput[][] = Array.from({ length: items.length + 1 }, () => []);
  let keptBefore = 0;
  original.forEach((input, index) => {
    if (input.itemRef) {
      // delete answers true one time for each key, so a repeated item counts once.
      if (kept.delete(itemRefKey(input.itemRef))) keptBefore++;
      return;
    }
    beforeItem[index > lastItem ? items.length : keptBefore].push(input);
  });
  return beforeItem.flatMap((inputs, i) => (i < items.length ? [...inputs, { itemRef: items[i] }] : inputs));
}
