# Jenkins bar and theme

Varroa adds a bar to each Jenkins controller that it manages. The bar
shows the controller name and the mite status. It links back to the
controller in Varroa.

## The bar

The bar sits above the Jenkins page header. It is part of the page flow.
It scrolls away with the page, so the Jenkins header keeps its position.

The bar shows:

- The Varroa mark and the controller name.
- The mite status: "Mite linked" or "Mite offline".
- The cluster and namespace of the controller.
- An "Open in Varroa" link.
- The account menu, for a signed-in user.
- A break-glass marker that says the session is audited, for a break-glass session.

The bar shows icons only at 640 px and narrower. It hides the cluster
and namespace at 768 px and narrower.

## Colors

The bar uses the Varroa color tokens. When Jenkins uses its dark theme,
the bar uses the dark tokens too. Otherwise the bar uses the light
tokens.

The bar does not change any Jenkins element. Jenkins keeps its own
styles.

## Generated tokens

The color and layout tokens of the bar come from the frontend design
tokens. A generated sheet holds them for Jenkins. Do not edit the
generated sheet. To regenerate it, run `npm run gen:jenkins-tokens` in
the frontend project.
