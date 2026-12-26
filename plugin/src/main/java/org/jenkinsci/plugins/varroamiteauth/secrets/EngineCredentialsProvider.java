package org.jenkinsci.plugins.varroamiteauth.secrets;

import com.cloudbees.hudson.plugins.folder.AbstractFolder;
import com.cloudbees.plugins.credentials.Credentials;
import com.cloudbees.plugins.credentials.CredentialsMatcher;
import com.cloudbees.plugins.credentials.CredentialsProvider;
import com.cloudbees.plugins.credentials.CredentialsStore;
import com.cloudbees.plugins.credentials.CredentialsStoreAction;
import com.cloudbees.plugins.credentials.common.IdCredentials;
import com.cloudbees.plugins.credentials.common.StandardCredentials;
import com.cloudbees.plugins.credentials.domains.Domain;
import com.cloudbees.plugins.credentials.domains.DomainRequirement;

import hudson.Extension;
import hudson.model.Item;
import hudson.model.ItemGroup;
import hudson.model.ModelObject;
import hudson.model.Run;
import hudson.security.ACL;
import hudson.security.Permission;
import hudson.util.ListBoxModel;

import java.util.ArrayList;
import java.util.List;

import jenkins.model.Jenkins;

import org.jenkinsci.plugins.varroamiteauth.secrets.SecretsDeclarations.Declaration;
import org.springframework.security.core.Authentication;

/**
 * Gives the declared credentials of a tenant to each item of its folder. It serves no other item, not
 * the system, and no lookup with no item.
 *
 * <p>The ordinal is above the provider of the folder credentials, so a declaration wins against a
 * Kubernetes Secret with the same id. No method here asks the mite or the engine.
 */
@Extension(ordinal = 100)
public final class EngineCredentialsProvider extends CredentialsProvider {

    @Override
    public String getDisplayName() {
        return "Secrets engine";
    }

    /** The first folder above {@code item}, or the item itself. */
    private static String tenantOf(Item item) {
        String name = item.getFullName();
        int slash = name.indexOf('/');
        return slash < 0 ? name : name.substring(0, slash);
    }

    /** The declarations that this lookup can see and that have the type. {@code id} is null for all. */
    private static <C extends Credentials> List<C> find(Class<C> type, Item item, Authentication who,
            List<DomainRequirement> requirements, String id) {
        List<C> found = new ArrayList<>();
        // The provider of the folder credentials answers only this identity too.
        if (item == null || !ACL.SYSTEM2.equals(who)) {
            return found;
        }
        Run<?, ?> caller = null;
        for (Declaration declaration : SecretsDeclarations.get().of(tenantOf(item))) {
            if (id != null && !id.equals(declaration.id())) {
                continue;
            }
            Class<?> kind = EngineKinds.typeOf(declaration.kind());
            if (kind == null || !type.isAssignableFrom(kind)) {
                continue;
            }
            if (found.isEmpty()) {
                caller = EngineCredential.callerOf(item);
            }
            found.add(type.cast(EngineKinds.make(declaration, item, caller, requirements)));
        }
        return found;
    }

    @Override
    public <C extends Credentials> List<C> getCredentialsInItem(Class<C> type, Item item, Authentication who,
            List<DomainRequirement> requirements) {
        return find(type, item, who, requirements, null);
    }

    @Override
    public <C extends Credentials> List<C> getCredentialsInItemGroup(Class<C> type, ItemGroup group, Authentication who,
            List<DomainRequirement> requirements) {
        return find(type, group instanceof Item item ? item : null, who, requirements, null);
    }

    @Override
    public <C extends IdCredentials> C getCredentialByIdInItem(String id, Class<C> type, Item item,
            Authentication who, List<DomainRequirement> requirements) {
        return find(type, item, who, requirements, id).stream().findFirst().orElse(null);
    }

    @Override
    public <C extends IdCredentials> C getCredentialByIdInItemGroup(String id, Class<C> type, ItemGroup<?> group,
            Authentication who, List<DomainRequirement> requirements) {
        return find(type, group instanceof Item item ? item : null, who, requirements, id).stream().findFirst().orElse(null);
    }

    @Override
    public <C extends IdCredentials> ListBoxModel getCredentialIdsInItem(Class<C> type, Item item, Authentication who,
            List<DomainRequirement> requirements, CredentialsMatcher matcher) {
        return ids(find(type, item, who, requirements, null), matcher);
    }

    private static ListBoxModel ids(List<? extends IdCredentials> found, CredentialsMatcher matcher) {
        ListBoxModel ids = new ListBoxModel();
        for (IdCredentials credential : found) {
            if (matcher.matches(credential)) {
                ids.add(new EngineCredentialName().getName((StandardCredentials) credential), credential.getId());
            }
        }
        return ids;
    }

    @Override
    public <C extends IdCredentials> ListBoxModel getCredentialIdsInItemGroup(Class<C> type, ItemGroup group,
            Authentication who, List<DomainRequirement> requirements, CredentialsMatcher matcher) {
        return ids(find(type, group instanceof Item item ? item : null, who, requirements, null), matcher);
    }

    /** The folder of a tenant with a declaration has a store. Each other context has none. */
    @Override
    public CredentialsStore getStore(ModelObject context) {
        return context instanceof AbstractFolder<?> folder && folder.getParent() == Jenkins.get()
                && !SecretsDeclarations.get().of(folder.getName()).isEmpty() ? new Store(folder) : null;
    }

    /** The declared credentials of one tenant folder. A person changes them on the Tenant, and not here. */
    static final class Store extends CredentialsStore {

        private final AbstractFolder<?> folder;
        private final StoreAction action = new StoreAction(this);

        Store(AbstractFolder<?> folder) {
            super(EngineCredentialsProvider.class);
            this.folder = folder;
        }

        @Override
        public ModelObject getContext() {
            return folder;
        }

        @Override
        public boolean hasPermission2(Authentication who, Permission permission) {
            return VIEW.equals(permission) && folder.getACL().hasPermission2(who, permission);
        }

        @Override
        public List<Credentials> getCredentials(Domain domain) {
            return Domain.global().equals(domain) && hasPermission(VIEW)
                    ? find(Credentials.class, folder, ACL.SYSTEM2, List.of(), null) : List.of();
        }

        @Override
        public CredentialsStoreAction getStoreAction() {
            return action;
        }

        @Override
        public boolean addCredentials(Domain domain, Credentials credentials) {
            return refuse();
        }

        @Override
        public boolean removeCredentials(Domain domain, Credentials credentials) {
            return refuse();
        }

        @Override
        public boolean updateCredentials(Domain domain, Credentials current, Credentials replacement) {
            return refuse();
        }

        private static boolean refuse() {
            throw new UnsupportedOperationException("The Tenant declares these credentials. Change them there.");
        }
    }

    /** The page of a store below {@code credentials/store/} of the folder. */
    public static final class StoreAction extends CredentialsStoreAction {

        private final Store store;

        StoreAction(Store store) {
            this.store = store;
        }

        @Override
        public CredentialsStore getStore() {
            return store;
        }
    }
}
